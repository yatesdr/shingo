package www

import (
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/gorilla/sessions"

	"shingo/protocol/debuglog"
	"shingo/protocol/lockcheck"
	"shingo/shared"
	"shingocore/config"
	"shingocore/engine"
	"shingocore/internal/lockorder"
)

// Handlers holds dependencies for HTTP handlers.
//
// Phase 6.5 (2026-04-25) split the engine dependency into two fields
// of different interface types so that compile-time enforcement
// constrains where orchestration verbs can be reached:
//
//   - h.engine (ServiceAccess) — narrow surface, 46 methods. CRUD-only
//     handlers and read-only state queries use this. Calling
//     orchestration verbs through h.engine fails to compile because
//     those methods are not on ServiceAccess.
//   - h.orchestration (EngineOrchestration) — wide surface adding 16
//     verbs (direct orders, scene sync, cross-edge messaging, live
//     reconfig, cms feed health). Embeds ServiceAccess so it can also
//     reach service accessors and state queries.
//
// Both counts measured 2026-08-19 and again 2026-10-25, when SaveLoader
// joined (they had drifted to 50 and 13 meanwhile); they read "~25" and "12"
// from the 6.5 split onwards and were never re-measured. engine_iface_width_test.go
// asserts them now — and it is the reason this prose is right: the 12
// above was correct until CMSFeedHealth joined the wide surface, and the
// test failed on the count while the sentence beside it went on saying
// 12. A number in a comment is only as good as the thing that checks it,
// so when the test moves, this moves with it.
//
// In production both fields point to the same *engine.Engine. In tests
// they may differ (a service-only test fixture can leave orchestration
// nil so any accidental orchestration call panics with a clear stack).
type Handlers struct {
	engine        ServiceAccess
	orchestration EngineOrchestration
	sessions      *sessions.CookieStore
	tmpls         map[string]*template.Template
	eventHub      *EventHub
	debugLog      *debuglog.Logger

	// configMu is the config page's one save mutex: held across the whole
	// save (copy, validate, ping, write, swap). The save door is the only
	// place Core writes its config file.
	configMu lockcheck.Mutex[lockorder.ConfigSave]
	// pingDB checks a changed database section before the save writes it.
	// nil (production) means HealthService().TestDatabase; the pins stub it.
	pingDB func(config.DatabaseConfig) error
	// boot is the restart-only settings as read at process start, for the
	// config page's restart notice. nil (most tests) means no notice.
	boot bootSnapshot
}

// NewRouter registers all HTTP endpoints for shingo-core.
//
// To find a handler: grep for the URL path → handler func name → handlers_*.go.
//
// Route layout:
//
//	/events                — SSE stream (outside compression middleware)
//	/                      — Public pages (dashboard, login, nodes, orders, robots, etc.)
//	/api/* (public)        — JSON reads (nodes, orders, bins, payloads, telemetry)
//	/api/* (protected)     — Write API (test orders, payloads, bins, nodegroups, fleet, recovery)
//	/* (protected)         — Admin pages (test-orders, config, diagnostics, CRUD forms)
//
// Auth boundary: h.requireAuth middleware. The public /api group is reads.
// An Edge's acts (the LOAD, the CLEAR, the count, the hold, the home clear,
// the reads that compute an answer) are asks over the broker, answered through
// www.Doors (AskDoors); none is routed here. Everything after requireAuth
// needs a login.
// Handlers live in handlers_*.go files grouped by domain (bins, nodes, payloads, etc.).
//
// doors is the door bodies the ask server answers through (NewDoors over the
// same engine): its event hub is the router's, so a write that came by an ask
// redraws Core's own pages.
func NewRouter(eng *engine.Engine, doors *Doors, dbg *debuglog.Logger) (http.Handler, func(), error) {
	hub := doors.hub
	hub.Start()
	hub.SetupEngineListeners(eng)

	dbg.SetOnEntry(func(e debuglog.Entry) {
		hub.Broadcast("debug-log", sseJSON(e))
	})

	sessionStore := newSessionStore(eng.AppConfig().Web.SessionSecret)

	// Fold the yaml `timezone:` into plantLocation BEFORE any template is
	// parsed or request served — formatTime and the layout's PLANT_TZ inline
	// both read it. Precedence and source-naming log: plant_timezone.go.
	applyPlantTimezoneConfig(eng.AppConfig().Timezone)

	// Parse layout + partials as a base template set. Each page is cloned separately
	// to avoid the "last define wins" problem with {{define "content"}}.
	base := template.New("").Funcs(templateFuncs(eng.NodeService()))
	base = template.Must(base.ParseFS(templateFS, "templates/layout.html", "templates/partials/*.html"))

	// Discover page templates via fs.Glob — new templates are picked up
	// automatically without code changes. Layout is the base, not a page.
	pages, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, nil, fmt.Errorf("glob templates: %w", err)
	}
	tmpls := make(map[string]*template.Template, len(pages))
	for _, p := range pages {
		name := p[len("templates/"):]
		if name == "layout.html" {
			continue // layout is the base template, not a page
		}
		clone := template.Must(base.Clone())
		clone = template.Must(clone.ParseFS(templateFS, p))
		tmpls[name] = clone
	}

	h := &Handlers{
		engine:        eng, // ServiceAccess — narrow surface for CRUD handlers
		orchestration: eng, // EngineOrchestration — wide surface for flow handlers
		sessions:      sessionStore,
		tmpls:         tmpls,
		eventHub:      hub,
		debugLog:      dbg,
		boot:          takeBootSnapshot(eng.AppConfig()),
	}

	h.ensureDefaultAdmin()

	r := chi.NewRouter()
	r.Use(middleware.Recoverer)

	// SSE — must be outside compression middleware. Compression buffers
	// defeat streaming flushes and cause stale connection buildup when
	// navigating between pages.
	r.Get("/events", hub.SSEHandler)

	// Static files — also outside compression: the handler sends the gzip it
	// built at start-up, so Compress would only spend CPU per request on what
	// is already done. static_assets.go.
	h.registerStatic(r)

	// Everything else gets compressed
	r.Group(func(r chi.Router) {
		r.Use(middleware.Compress(5))

		// ── Public pages ───────────────────────────────────────
		// Wave 2 (Q-035): "/" is now the Operations Overview (the snapshot page).
		// SB's call (2026-06-10): the original Dashboard (active-orders /
		// system-health) landing stays the home page; Overview lives in the
		// Dashboards dropdown at /overview.
		r.Get("/", h.handleDashboard)
		// The Dashboard's Active Orders card alone, for the page's live swap
		// on order-update (W4). Public like the page: same data, same audience.
		r.Get("/dashboard-active-orders", h.handleDashboardActiveOrders)
		r.Get("/overview", h.handleOverview)
		r.Get("/login", h.handleLoginPage)
		r.Post("/login", h.handleLogin)
		r.Get("/logout", h.handleLogout)
		r.Get("/nodes", h.handleNodes)
		r.Get("/orders", h.handleOrders)
		// The board's row fragment. Same filter params as /orders; used by the
		// SSE handler to refresh rows instead of reloading the page.
		r.Get("/orders/rows", h.handleOrdersRows)
		r.Get("/orders/detail", h.handleOrderDetail)
		r.Get("/robots", h.handleRobots)
		// The plant wiki's viewer: the repo's wiki/ folder read-only, rendered.
		// Public like the other shop-floor reads; it is a reader, not a writer.
		// The tab opens the Home page; the all-pages listing lives at /wiki/all.
		r.Get("/wiki", h.handleWiki)
		r.Get("/wiki/all", h.handleWikiIndex)
		r.Get("/wiki/*", h.handleWikiPage)
		r.Get("/inventory", h.handleInventory)
		// The count ledger lists that left /inventory, as they were (2026-10-29).
		r.Get("/inventory/count-history", h.handleInventoryCountHistory)
		// The demand GRAIN. There used to be a /demand quota page beside it
		// under a near-identical name; it went with its table at v106.
		r.Get("/demand-episodes", h.handleDemandEpisodes)
		// 5.12 — origin-indexed forensics: one demand and every order it
		// spawned, each linking to its /missions/{orderID} detail below.
		r.Get("/demand-episodes/{originID}", h.handleDemandEpisodeDetail)
		// Phase 6 (5.7): orders that should have carried an origin and did not.
		// A different GRAIN from the page above — an orphan has no episode by
		// definition, so it has no row there. See handlers_orphans.go.
		r.Get("/orphans", h.handleOrphans)
		// Phase 6 (5.10): cycle time from the applied-BinUOPDelta audit trail.
		r.Get("/cycle-time", h.handleCycleTime)
		// Phase 6 (5.11): the two readings a starved cell can produce, kept
		// apart — an open demand episode past its worry line, and a carrier
		// whose binding ShinGo has held long enough for the count to have
		// drifted. NOT "material downtime": nothing here records whether a line
		// stopped, and a negative ledger is a cycle count. See
		// handlers_material_flags.go.
		r.Get("/material-flags", h.handleMaterialFlags)
		r.Get("/missions", h.handleMissions)
		r.Get("/missions/{orderID}", h.handleMissionDetail)
		// Wall displays: the per-instance display for a floor monitor
		// (public, no nav). Framed by default so a person clicking from the
		// hub keeps Core's chrome; ?kiosk=1 is the chromeless page a monitor
		// actually loads.
		//
		// THE NAME BOUNDARY IS DELIBERATE AND IT IS ONLY HERE. Owner decision
		// 11 renamed what a passer-by reads off a screen, so the PAGE routes
		// moved. The stored entity is still a `dashboard`: the table, the API
		// namespace under /api, DashboardService and domain.Dashboard all keep
		// that name. Renaming those serves nothing a passer-by can see and
		// would break every kiosk and script holding an API URL — and unlike a
		// page rename, an API rename is not undoable with a redirect.
		r.Get("/wall-display/{id}", h.handleWallDisplay)
		// The old path, 301 and CARRYING THE QUERY STRING. See
		// handleWallDisplayMoved: dropping it silently reframes every monitor.
		r.Get("/dashboard/{id}", h.handleWallDisplayMoved)
		// Production-heartbeat kiosk (Phase F): chromeless wall display of cell
		// rhythm. Public, no nav — open full-screen on a floor monitor.
		r.Get("/heartbeat", h.handleHeartbeatKiosk)
		// The Maintenance tab's chromeless wall page: the same panel at its own
		// URL for a shop-floor monitor, reads public like every kiosk.
		r.Get("/maintenance-kiosk", h.handleMaintenanceKiosk)
		r.Get("/board", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/dashboards", http.StatusMovedPermanently)
		})
		// Both land on the hub at "/", which is where wall displays are made
		// and edited. /wall-displays exists so the URL owner decision 11 names
		// resolves to something; /dashboards is the old one.
		//
		// PUBLIC, and /dashboards MOVED HERE to be. It sat in the auth group,
		// which meant a route whose entire body is `Redirect(w, r, "/")` —
		// to handleDashboard, registered public in this same group — demanded
		// a login first.
		// The visible effect is on /board, the old public board URL: its 301
		// lands on /dashboards, so a shop-floor bookmark walked into a login
		// wall on the way to a page it was always allowed to see. Nothing is
		// exposed by this; the destination was already public and the handler
		// reads nothing.
		r.Get("/wall-displays", h.handleWallDisplaysMoved)
		r.Get("/dashboards", h.handleWallDisplaysMoved)
		// First enabled wall display of a kind, for a typed or bookmarked URL.
		// NOT a nav dropdown — the comment that said so outlived the dropdown;
		// nothing in layout.html has linked here for some time.
		r.Get("/board/{kind}", h.handleBoardKindRedirect)

		// ── API routes ─────────────────────────────────────────
		r.Route("/api", func(r chi.Router) {

			// ── Public API (read-only, no auth) ────────────────

			// Dev sim control (live speed toggle). Sim builds only — a
			// no-op stub in production (sim_routes_stub.go).
			h.registerSimRoutes(r)

			// Nodes
			r.Get("/nodes", h.apiListNodes)
			r.Get("/nodes/inventory", h.apiNodePayloads)
			r.Get("/nodes/occupancy", h.apiNodeOccupancy)
			r.Get("/nodes/detail", h.apiNodeDetail)
			r.Get("/nodes/bin-types", h.apiGetNodeBinTypes)
			// Kanban-group config: read beside the other node reads, written
			// under auth below. The section is admin-only on screen; the read is
			// public for the same reason /nodes/detail is — it is what the node
			// IS, and the shop floor gets to look at that.
			r.Get("/nodes/kanban", h.apiKanban)
			r.Get("/nodes/kanban/families", h.apiKanbanFamilies)
			r.Get("/nodes/process-options", h.apiKanbanProcessOptions)
			r.Get("/nodestate", h.apiNodeState)
			// Loaders are part of the node layout (shop-floor read access) — the
			// box render reads this; all loader WRITES stay auth-gated below.
			r.Get("/loader/list", h.apiListLoaders)
			r.Get("/bin-types", h.apiListBinTypes)
			r.Get("/fleet/robot-groups", h.apiRobotGroups)
			r.Get("/map/points", h.apiScenePoints)
			// The waiting-point picker's view of the same data: slim and searchable.
			r.Get("/map/marks", h.apiSceneMarks)
			r.Get("/nodes/lane-waiting", h.apiLaneWaiting)
			r.Get("/nodes/lane-gate-points", h.apiLaneGatePoints)
			r.Get("/map/edges", h.apiSceneEdges)
			// Structure lives beside structure. Areas and reflectors are not
			// owned by the page that first needed them.
			r.Get("/map/areas", h.apiSceneAreas)
			r.Get("/map/reflectors", h.apiSceneReflectors)
			r.Get("/map/diffs", h.apiSceneDiffs)
			r.Get("/stations", h.apiStations)
			r.Get("/plant/timezone", h.apiPlantTimezone)

			// Orders & missions
			r.Get("/orders", h.apiListOrders)
			r.Get("/orders/detail", h.apiGetOrder)
			r.Get("/orders/enriched", h.apiGetOrderEnriched)
			r.Get("/dispatch/preview-capacity", h.apiPreviewDropoffCapacity)
			r.Get("/dispatch/anomalies", h.apiListTransitAnomalies)
			r.Get("/missions", h.apiListMissions)
			r.Get("/missions/stats", h.apiMissionStats)
			r.Get("/missions/stats/v2", h.apiMissionStatsV2)
			r.Get("/missions/active", h.apiMissionsActive)
			r.Get("/missions/alerts", h.apiMissionsAlerts)
			r.Get("/missions/timeseries", h.apiMissionTimeseries)
			r.Get("/missions/breakdown", h.apiMissionBreakdown)
			r.Get("/missions/dwell", h.apiMissionDwell)
			r.Get("/missions/faults", h.apiMissionFaults)
			r.Get("/missions/failures", h.apiMissionFailures)
			r.Get("/missions/{orderID}", h.apiGetMission)

			// Robots
			r.Get("/robots", h.apiRobotsStatus)
			r.Get("/robots/fleet", h.apiRobotsFleet)
			// The localization overlay for the robots page: lane state, zones,
			// reflectors and the map change log. Geometry stays on /api/map/edges.
			r.Get("/robots/localization", h.apiLocalizationBoard)
			// The change annotation for one lane, on demand -- most lanes have
			// never been edited, so it is not folded into the board payload.
			r.Get("/robots/lane-change", h.apiLaneChange)
			// The Fleet tab's history and the Maintenance tab (setup, record,
			// and each robot's call-over refusal).
			r.Get("/robots/hours", h.apiRobotHours)
			r.Get("/robots/maintenance", h.apiRobotMaintenance)
			// The kiosk wall's two writes sit here, PUBLIC, because the wall
			// has no session: the doors themselves demand a person's session
			// or the kiosk key (v193), and audit which.
			r.Post("/robots/maintenance/call-over", h.apiRobotCallOver)
			r.Post("/robots/maintenance/release", h.apiRobotMaintenanceRelease)
			// The Device Config tab: the fleet matrix over stored pulls.
			r.Get("/robots/device-config", h.apiRobotDeviceConfig)

			// Operations Overview (plant footprint)
			r.Get("/footprint", h.apiFootprint)

			// Cells — production heartbeat (slice 5, §12) + cell config (Phase E)
			r.Get("/cells", h.apiCellsList)
			r.Get("/cells/catalog", h.apiCellsCatalog) // Q-034 auto-derived catalog

			r.Get("/cells/{id}/heartbeat", h.apiCellHeartbeat)
			r.Get("/cells/{id}/stops", h.apiCellStops)
			r.Get("/cells/{id}/state", h.apiCellState)

			// The /parts/produced, /parts/mission-duration and /parts/consumption
			// reads were removed 2026-10-05: nothing in any module fetched them
			// (census in the core-ui-cleanup report, round 2). The rename that
			// TestCycleNamesOneMeasurement guards still holds for any new route.

			// Board
			r.Get("/board/orders", h.handleBoardOrders)

			// Dashboards (read) — public so a wall display (or a future
			// standalone display host) can fetch definitions without auth.
			//
			// STILL `dashboards`, on purpose, after the page routes became
			// /wall-display. This is the stored entity's name and it matches
			// the table; a URL a monitor or a script holds is not a thing a
			// passer-by reads, which is all decision 11 was about.
			r.Get("/dashboards", h.apiListDashboards)
			r.Get("/dashboards/{id}", h.apiGetDashboard)
			r.Get("/dashboards/{id}/cells", h.apiDashboardCells) // refactor #4: per-dashboard heartbeat cells
			r.Get("/dashboards/{id}/node-report", h.apiDashboardNodeReport)

			// Payloads & manifest
			r.Get("/payloads/templates", h.apiListPayloads)
			r.Get("/payloads/templates/manifest", h.apiGetPayloadManifestTemplate)
			// The parts TABLE (a part number and its cat id), not the dashboard's
			// per-part metrics under /parts/* above. Read-only and public for the
			// same reason the manifest read is: the payloads form asks whether a
			// typed part number is already known before the operator has done
			// anything worth authorising.
			r.Get("/parts", h.apiListParts)
			r.Get("/parts/lookup", h.apiGetPart)
			r.Get("/payloads/templates/bin-types", h.apiGetPayloadBinTypes)
			r.Get("/payloads", h.apiListPayloads)
			// Quality containment: the flag rows + held bins (public read —
			// the Edge's containment screens render state, they do not hold
			// Core credentials). The write is session-gated below.
			r.Get("/payloads/detail", h.apiGetPayload)
			r.Get("/payloads/manifest", h.apiListManifest)
			r.Get("/payloads/by-node", h.apiPayloadsByNode)

			// Bins
			r.Get("/bins/by-node", h.apiBinsByNode)
			r.Get("/bins/available", h.apiListAvailableBins)
			r.Get("/bins/detail", h.apiBinDetail)
			r.Get("/bins/rows", h.apiBinRows)

			// Telemetry
			// What releasing an order would let its robot do next, per act
			// (handlers_release_points.go).
			// A dedicated loader home's clear: the Edge's one request, Core authors
			// the orders (engine/clear_home.go).
			// Quality containment: the per-bin hold marker, set by the Edge's
			// station action when its operator sends a bin to containment.
			// Machine path (telemetry group), like bin-load/bin-clear.
			r.Get("/telemetry/e-maint", h.apiEMaintRobotTelemetry)
			r.Get("/telemetry/e-maint/download", h.apiEMaintRobotTelemetryDownload)

			// Inventory & diagnostics
			r.Get("/inventory/loop", h.apiInventoryLoop)
			r.Get("/inventory/anomaly-summary", h.apiInventoryAnomalySummary)
			r.Get("/inventory/ledger-exceptions", h.apiInventoryLedgerExceptions)
			r.Get("/nodes/kanban/levels", h.apiKanbanLevels)
			r.Get("/sourceability/events", h.apiSourceabilityEvents)
			r.Get("/core/health", h.apiCoreHealth)
			r.Get("/inventory/rejected-deltas", h.apiInventoryRejectedDeltas)
			r.Get("/inventory/invariant", h.apiInventoryInvariant)
			r.Get("/buckets", h.apiBuckets)

			// Audit (Item 10) — bin_uop_ledger read endpoints
			r.Get("/audit/bin/{id}", h.apiAuditBinTimeline)
			r.Get("/audit/discrepancies", h.apiAuditDiscrepancies)
			r.Get("/cms-transactions", h.apiListCMSTransactions)
			r.Get("/cms-health", h.apiCMSHealth)
			r.Get("/outbox/deadletters", h.apiListDeadLetterOutbox)
			r.Get("/reconciliation", h.apiReconciliation)
			r.Get("/recovery/actions", h.apiListRecoveryActions)
			r.Get("/health", h.apiHealthCheck)

			// ── Protected API (auth required) ──────────────────
			r.Group(func(r chi.Router) {
				r.Use(h.requireAuth)

				// Inventory export
				r.Get("/inventory/export", h.apiInventoryExport)

				// Configuration page: its one save door and its Test
				// connection (the page itself is GET /config, below).
				r.Put("/config", h.apiConfigSave)
				r.Post("/config/test-database", h.apiConfigTestDatabase)

				// Edges — ask edge(s) to re-send their registration + catalog (Q-034)
				r.Post("/edges/reregister", h.apiEdgeReregister)

				// Edge identity (v66). See handlers_edges.go for why there is
				// no "re-issue" endpoint: handing an existing uid to
				// replacement hardware is the operator reading it off this
				// list, and Core still holding it is the entire design.
				r.Get("/edges", h.apiEdges)
				r.Post("/edges/enroll", h.apiEdgeEnroll)
				r.Post("/edges/claim", h.apiEdgeClaim)
				r.Post("/edges/rename", h.apiEdgeRename)
				r.Post("/edges/rebind", h.apiEdgeRebind)
				r.Post("/edges/remove", h.apiEdgeRemove)

				// Node management
				r.Post("/nodes/bin-types", h.apiSetNodeBinTypes)
				r.Post("/nodes/properties/set", h.apiNodePropertySet)
				// The display name: the person-readable label, the only name
				// an edit box may touch (handlers_nodes.go) - the node's own
				// name is the fleet's identity and scenesync owns it.
				r.Post("/nodes/{id}/display-name", h.apiNodeDisplayNameSet)
				// Kanbans: one endpoint per thing an operator edits.
				// A single save-everything call would have to decide what an
				// omitted field means, and both answers are wrong — one deletes
				// a level when the form fails to populate, the other makes
				// clearing impossible.
				r.Post("/nodes/kanban/check-types", h.apiKanbanCheckTypes)
				r.Post("/nodes/kanban/settings", h.apiKanbanSettingsSet)
				r.Post("/nodes/kanban/pools", h.apiKanbanPoolsSet)
				r.Post("/nodes/kanban/level", h.apiKanbanLevelSet)
				r.Post("/nodes/kanban/level/remove", h.apiKanbanLevelRemove)
				r.Post("/nodes/kanban/sources", h.apiKanbanSourcesSet)
				r.Post("/nodes/kanban/supports", h.apiKanbanSupportsSet)
				r.Post("/nodes/properties/delete", h.apiNodePropertyDelete)
				r.Post("/nodes/reparent", h.apiReparentNode)

				// Test orders (Kafka path)
				r.Get("/test-orders", h.apiTestOrdersList)
				r.Get("/test-orders/detail", h.apiTestOrderDetail)
				r.Post("/test-orders/submit", h.apiTestOrderSubmit)
				r.Post("/test-orders/submit/complex", h.apiKafkaComplexOrderSubmit)
				r.Post("/test-orders/cancel", h.apiTestOrderCancel)
				r.Post("/test-orders/receipt", h.apiTestOrderReceipt)
				r.Get("/test-orders/robots", h.apiTestRobots)
				r.Get("/test-orders/scene-points", h.apiTestScenePoints)

				// Test orders (direct dispatch path)
				r.Get("/test-orders/direct", h.apiDirectOrdersList)
				r.Post("/test-orders/direct", h.apiDirectOrderSubmit)
				r.Post("/test-orders/direct/complex", h.apiDirectComplexOrderSubmit)
				r.Post("/test-orders/direct/release", h.apiDirectOrderRelease)
				r.Post("/test-orders/direct/receipt", h.apiDirectOrderReceipt)

				// Test commands
				r.Post("/test-commands/submit", h.apiTestCommandSubmit)
				r.Post("/test-commands/cancel", h.apiTestCommandCancel)
				r.Get("/test-commands", h.apiTestCommandsList)
				r.Get("/test-commands/status", h.apiTestCommandStatus)

				// Payload templates
				r.Post("/payloads/templates/create", h.apiCreatePayloadTemplate)
				// Quality containment: the per-payload flag write. Core-owned
				// state; the dispatch divert is its only reader. See
				// handlers_containment.go for the shape and the no-route guard.
				r.Post("/containment/payload", h.apiSetPayloadContainment)
				r.Post("/payloads/templates/update", h.apiUpdatePayloadTemplate)
				// Bulk import (.csv/.xlsx): one row per manifest part, code
				// repeated. Skips duplicates, reports per-row results.
				r.Post("/payloads/templates/import", h.apiImportPayloadTemplates)
				r.Post("/payloads/templates/bin-types", h.apiSavePayloadBinTypes)
				// Advanced load sequences: dropdown source + on-demand Check.
				r.Get("/payloads/templates/sequences", h.apiListLoadSequences)
				// Overwrites a part's cat id. Behind auth and separate from every
				// manifest save on purpose — a save REFUSES a conflicting cat id,
				// and this is the explicit answer to that refusal.
				r.Post("/parts/catid", h.apiSetPartCATID)
				r.Get("/payloads/templates/check-sequence", h.apiCheckLoadSequence)

				// Manifest items
				r.Post("/payloads/manifest/create", h.apiCreateManifestItem)
				r.Post("/payloads/manifest/update", h.apiUpdateManifestItem)
				r.Post("/payloads/manifest/delete", h.apiDeleteManifestItem)
				r.Post("/payloads/confirm-manifest", h.apiConfirmManifest)
				r.Get("/payloads/events", h.apiListPayloadEvents)

				// Bins
				r.Post("/bins/bulk-register", h.apiBulkRegisterBins)
				r.Post("/bins/action", h.apiBinAction)
				r.Post("/bins/bulk-action", h.apiBulkBinAction)
				r.Post("/bins/request-move", h.apiRequestBinMove)

				// Node groups
				r.Post("/nodegroup/create", h.apiCreateNodeGroup)
				r.Get("/nodegroup/layout", h.apiGetGroupLayout)
				r.Post("/nodegroup/delete", h.apiDeleteNodeGroup)
				r.Post("/nodegroup/add-lane", h.apiAddLane)
				r.Post("/nodegroup/reorder-lane", h.apiReorderLaneSlots)
				r.Post("/loader/create", h.apiCreateLoader)
				r.Post("/loader/create-two-stage", h.apiCreateTwoStageLoader)
				r.Post("/loader/update", h.apiUpdateLoader)
				r.Post("/loader/set-payload", h.apiSetLoaderPayload)
				r.Post("/loader/set-home", h.apiSetLoaderHome)
				r.Post("/loader/remove-home", h.apiRemoveLoaderHome)
				r.Post("/loader/reorder-homes", h.apiReorderLoaderHomes)
				r.Post("/loader/remove-payload", h.apiRemoveLoaderPayload)
				r.Post("/loader/set-quota", h.apiSetLoaderQuota)
				r.Post("/loader/remove-quota", h.apiRemoveLoaderQuota)
				r.Post("/loader/set-window-bin-types", h.apiSetWindowBinTypes)
				r.Post("/loader/delete", h.apiDeleteLoader)
				r.Post("/loader/calculate", h.apiCalculateThreshold)
				// NOTE: GET /loader/list is registered in the PUBLIC block above
				// (loaders render read-only on the shop-floor Nodes page).

				// Fleet
				r.Post("/fleet/proxy", h.apiFleetProxy)

				// Robots
				r.Post("/robots/availability", h.apiRobotSetAvailability)
				r.Post("/robots/retry", h.apiRobotRetryFailed)
				r.Post("/robots/force-complete", h.apiRobotForceComplete)
				r.Post("/robots/control", h.apiRobotControl)
				r.Post("/robots/move", h.apiRobotMoveTo)
				r.Post("/robots/maintenance/setup", h.apiRobotMaintenanceSetup)
				// The kiosk key: read to build the Kiosk link, regenerate to
				// rotate it. Signed-in only; the key never rides a public read.
				r.Get("/robots/maintenance/kiosk-key", h.apiRobotMaintenanceKioskKey)
				r.Post("/robots/maintenance/kiosk-key/regenerate", h.apiRobotMaintenanceKioskKeyRegenerate)
				// One robot's Device Config pull end-to-end: it drives real
				// relay traffic, so it sits with the robot controls.
				r.Post("/robots/device-config/pull", h.apiRobotDeviceConfigPull)

				// Orders
				r.Post("/orders/terminate", h.apiTerminateOrder)
				r.Post("/orders/hard-release", h.apiHardReleaseOrder)
				r.Post("/orders/reissue-terminate", h.apiReissueTerminate)
				r.Post("/orders/priority", h.apiSetOrderPriority)
				r.Post("/orders/spot", h.apiManualOrderSubmit)
				r.Post("/dispatch/clear-anomaly", h.apiClearTransitAnomaly)

				// Outbox & recovery
				r.Post("/outbox/replay", h.apiReplayOutbox)
				r.Post("/recovery/repair", h.apiRepairAnomaly)

				// Fire alarm
				r.Get("/fire-alarm/status", h.apiFireAlarmStatus)
				r.Post("/fire-alarm/trigger", h.apiFireAlarmTrigger)

				// Dashboards (write) — management CRUD behind auth. Reads
				// live in the public API group above.
				r.Post("/dashboards", h.apiCreateDashboard)
				r.Put("/dashboards/{id}", h.apiUpdateDashboard)
				r.Delete("/dashboards/{id}", h.apiDeleteDashboard)
			})
		})

		// ── Protected pages (auth required) ────────────────────
		r.Group(func(r chi.Router) {
			r.Use(h.requireAuth)

			// Admin pages
			r.Get("/test-orders", h.handleTestOrders)
			r.Get("/payloads", h.handlePayloadsPage)
			r.Get("/sourcing", h.handleSourcing)
			r.Get("/bins", h.handleBins)
			r.Get("/diagnostics", h.handleDiagnostics)
			r.Get("/config", h.handleConfig)
			r.Post("/config/test-email", h.handleConfigTestEmail)
			r.Post("/config/test-alert", h.handleConfigTestAlert)
			r.Post("/config/password", h.handleConfigPassword)
			r.Get("/fleet-explorer", h.handleFleetExplorer)
			r.Get("/admin/cells", h.handleCellsAdmin)
			// Stations — enrolled edges and the display-name rename. Auth-gated
			// to match POST /api/edges/rename, which the page calls.
			r.Get("/edges", h.handleEdgesAdmin)

			// Node CRUD
			r.Post("/nodes/create", h.handleNodeCreate)
			r.Post("/nodes/update", h.handleNodeUpdate)
			r.Post("/nodes/delete", h.handleNodeDelete)
			r.Post("/nodes/sync-fleet", h.handleNodeSyncFleet)
			r.Post("/nodes/sync-scene", h.handleSceneSync)

			// Payload CRUD
			r.Post("/payloads/create", h.handlePayloadCreate)
			r.Post("/payloads/update", h.handlePayloadUpdate)
			r.Post("/payloads/delete", h.handlePayloadDelete)
			// Quality containment toggle — the payloads screen's form POST.
			r.Post("/payloads/containment", h.handlePayloadContainment)

			// Bin & bin-type CRUD
			r.Post("/bin-types/create", h.handleBinTypeCreate)
			r.Post("/bin-types/update", h.handleBinTypeUpdate)
			r.Post("/bin-types/delete", h.handleBinTypeDelete)
			r.Post("/bin-types/family-keys", h.handleBinTypeFamilyKeys)
			r.Post("/bins/create", h.handleBinCreate)
			r.Post("/bins/retire", h.handleBinRetire)
		})
	}) // end compression group (wraps all routes except SSE)

	stopFn := func() {
		hub.Stop()
	}

	return r, stopFn, nil
}

func (h *Handlers) render(w http.ResponseWriter, r *http.Request, name string, data map[string]any) {
	tmpl, ok := h.tmpls[name]
	if !ok {
		log.Printf("render: template %q not found", name)
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	if _, exists := data["Authenticated"]; !exists {
		data["Authenticated"] = h.isAuthenticated(r)
	}
	// Never cache the HTML shell: it carries auth-gated markup + cache-busted
	// script tags that change on every deploy. Without this the browser (or a
	// service worker) serves a stale page after a rebuild — e.g. a new toolbar
	// button that's deployed but invisible until the user clears cache.
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	// Before the first write: the compression middleware reads Content-Type at
	// WriteHeader and skips compression when it is empty. See shared.SetHTMLContentType.
	shared.SetHTMLContentType(w)
	if err := tmpl.ExecuteTemplate(w, "layout", data); err != nil {
		log.Printf("render %s: %v", name, err)
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

// renderBare renders a standalone (chromeless) page by executing the
// template named by its own file rather than the shared "layout". Used for
// kiosk/display surfaces — the dashboard displays — that must not carry the
// admin nav. The template is a full <!DOCTYPE> document with no
// {{define "content"}} wrapper.
func (h *Handlers) renderBare(w http.ResponseWriter, name string, data map[string]any) {
	tmpl, ok := h.tmpls[name]
	if !ok {
		log.Printf("renderBare: template %q not found", name)
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	shared.SetHTMLContentType(w)
	if err := tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("renderBare %s: %v", name, err)
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}
