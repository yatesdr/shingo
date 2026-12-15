package www

import (
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strconv"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/service"
)

// dashboardTemplates maps a wall-display kind to the chromeless template that
// renders it: the platform is kind-agnostic, and adding a kind means
// registering a renderer template here (and a matching branch in the page JS).
var dashboardTemplates = map[string]string{
	"task-board":     "dashboard-display.html",
	"robot-map":      "dashboard-map.html",
	"heartbeat":      "heartbeat.html",
	"node-report":    "dashboard-node-report.html",
	"active-running": "running-dashboard.html",
}

// handleWallDisplay renders one wall display. By default it renders inside
// Core's chrome (the nav stays): a thin frame with a Fullscreen link around the
// kiosk page in an iframe. With ?kiosk=1 it renders the chromeless kiosk page
// itself (what the iframe loads and Fullscreen opens). The config is baked in
// server-side; the kiosk JS pulls live data from the public board API. Each
// kiosk template prints the display's name in its header, so the frame does not.
func (h *Handlers) handleWallDisplay(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid wall display id", http.StatusBadRequest)
		return
	}
	d, err := h.engine.DashboardService().Get(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if d == nil {
		http.Error(w, "dashboard not found", http.StatusNotFound)
		return
	}
	tmpl, ok := dashboardTemplates[d.Kind]
	if !ok {
		http.Error(w, "unsupported dashboard kind: "+d.Kind, http.StatusNotImplemented)
		return
	}
	if r.URL.Query().Get("kiosk") == "1" {
		h.renderBare(w, tmpl, map[string]any{"Dashboard": d})
		return
	}
	h.render(w, r, "dashboard-frame.html", map[string]any{"Page": "dashboard", "Dashboard": d})
}

// handleWallDisplayMoved answers the old /dashboard/{id} with a permanent
// redirect to /wall-display/{id}, carrying the query string: ?kiosk=1 selects
// the chromeless page a wall monitor points at, so a redirect that dropped it
// would put Core's nav bar across every floor screen, with no error anywhere.
// The id is re-parsed, so the Location is always a number this route makes.
// PIN: TestWallDisplayMoved_PreservesQueryString
func (h *Handlers) handleWallDisplayMoved(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid wall display id", http.StatusBadRequest)
		return
	}
	target := "/wall-display/" + strconv.FormatInt(id, 10)
	if q := r.URL.RawQuery; q != "" {
		target += "?" + q
	}
	http.Redirect(w, r, target, http.StatusMovedPermanently)
}

// handleBoardKindRedirect resolves /board/{kind} to the first enabled wall
// display of that kind by sort order, for a typed or bookmarked URL. With none
// configured it falls through to the hub so the operator can create one rather
// than hit a dead 404. Heartbeat has its own route (/heartbeat) because it
// additionally falls back to a bare kiosk.
//
// The framed form is right here: this route is reached by a person, never by a
// monitor. It used to be described as powering "the nav's Dashboards dropdown
// entries (Flight Board / Robot Map)" — there is no such dropdown in
// layout.html and nothing in the repo links to /board/{kind} at all.
func (h *Handlers) handleBoardKindRedirect(w http.ResponseWriter, r *http.Request) {
	kind := chi.URLParam(r, "kind")
	if boards, err := h.engine.DashboardService().List(); err == nil {
		best := -1
		for i := range boards {
			d := boards[i]
			if d.Kind == kind && d.Enabled && (best < 0 || d.SortOrder < boards[best].SortOrder) {
				best = i
			}
		}
		if best >= 0 {
			http.Redirect(w, r, "/wall-display/"+strconv.FormatInt(boards[best].ID, 10), http.StatusFound)
			return
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther) // none configured → the hub
}

// handleWallDisplaysMoved backs both /wall-displays and the old /dashboards.
// Neither is a page: wall displays are made and edited on the hub at "/", so
// both send you there. Both are public (see the routing comment); this handler
// reads nothing and can leak nothing.
func (h *Handlers) handleWallDisplaysMoved(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/", http.StatusFound)
}

// apiListDashboards returns every dashboard definition. Public read so a
// future standalone display host can pull the catalog over the wire.
func (h *Handlers) apiListDashboards(w http.ResponseWriter, r *http.Request) {
	list, err := h.engine.DashboardService().List()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, list)
}

// apiGetDashboard returns one dashboard definition by id.
func (h *Handlers) apiGetDashboard(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		h.jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	d, err := h.engine.DashboardService().Get(id)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if d == nil {
		h.jsonError(w, "dashboard not found", http.StatusNotFound)
		return
	}
	h.jsonOK(w, d)
}

// apiDashboardCells returns the cells a heartbeat dashboard shows — scoped to
// its stations with its per-dashboard overrides applied (refactor #4). Public:
// the heartbeat kiosk reads it (in place of /api/cells) when rendered as a board.
func (h *Handlers) apiDashboardCells(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		h.jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	d, err := h.engine.DashboardService().Get(id)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if d == nil {
		h.jsonError(w, "dashboard not found", http.StatusNotFound)
		return
	}
	cells, err := h.engine.HeartbeatService().DashboardCells(d.Stations, d.Config)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, cells)
}

// apiCreateDashboard inserts a dashboard (auth-gated). Validation failures
// (empty name, bad config JSON) surface as 400.
func (h *Handlers) apiCreateDashboard(w http.ResponseWriter, r *http.Request) {
	var in service.DashboardInput
	if !h.parseJSON(w, r, &in) {
		return
	}
	id, err := h.engine.DashboardService().Create(in)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.jsonOK(w, map[string]int64{"id": id})
}

// apiUpdateDashboard overwrites a dashboard (auth-gated).
func (h *Handlers) apiUpdateDashboard(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		h.jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	var in service.DashboardInput
	if !h.parseJSON(w, r, &in) {
		return
	}
	if err := h.engine.DashboardService().Update(id, in); err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.jsonSuccess(w)
}

// apiDeleteDashboard removes a dashboard (auth-gated).
func (h *Handlers) apiDeleteDashboard(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		h.jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	if err := h.engine.DashboardService().Delete(id); err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiStations returns the selectable station IDs for dashboard area scoping.
// The board filter matches an order's requester exactly (station_uid, or a Core
// actor in requested_by), so the list is built from values that can match: the
// distinct requesters seen on orders, plus every registered Edge's station id,
// so a fresh station is offerable before its first order. The dashboards admin
// renders these as checkboxes, not a free-text field.
func (h *Handlers) apiStations(w http.ResponseWriter, r *http.Request) {
	set := map[string]bool{}
	fromOrders, oErr := h.engine.OrderService().ListOrderStations()
	for _, s := range fromOrders {
		if s != "" {
			set[s] = true
		}
	}
	// One entry per registered Edge: its station id, nothing composed.
	// Scar: www-stations-no-composed-ids
	edges, eErr := h.engine.NodeService().ListEdges()
	for _, e := range edges {
		if e.StationUID == "" {
			continue
		}
		set[e.StationUID] = true
	}
	if oErr != nil && eErr != nil {
		h.jsonError(w, oErr.Error(), http.StatusInternalServerError)
		return
	}
	// The id is what round-trips; the label is only read. Every consumer is a
	// picker or filter that submits the id (dashboards.stations_json, the
	// missions/overview query strings), so a display name must not reach a
	// stored column (store/registry/registry.go, SetDisplayName). Unenrolled
	// stations (core-operator, core-direct, core-test) label as themselves.
	type stationOption struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	}
	ids := make([]string, 0, len(set))
	for s := range set {
		ids = append(ids, s)
	}
	sort.Strings(ids)

	ns := h.engine.NodeService()
	out := make([]stationOption, 0, len(ids))
	for _, id := range ids {
		out = append(out, stationOption{ID: id, Label: ns.StationName(id)})
	}
	h.jsonOK(w, out)
}

// nodeRow is one loader home position on the node-report kiosk.
type nodeRow struct {
	NodeName      string `json:"node_name"`
	GroupName     string `json:"group_name"`
	Occupied      bool   `json:"occupied"`
	PayloadCode   string `json:"payload_code"`
	UOPRemaining  int    `json:"uop_remaining"`
	IsActiveStyle bool   `json:"is_active_style"`
}

// payloadRow is one configured payload on the node-report kiosk, in
// shared-window mode where positions are not fixed to a part.
type payloadRow struct {
	PayloadCode   string `json:"payload_code"`
	Occupied      bool   `json:"occupied"`
	NodeName      string `json:"node_name"`
	GroupName     string `json:"group_name"`
	UOPRemaining  int    `json:"uop_remaining"`
	IsActiveStyle bool   `json:"is_active_style"`
}

// activeStylePayloads is the set of payload codes claimed by whatever style each
// process is currently running, which is what the kiosk highlights.
//
// Best-effort by design -- an unhighlighted board beats no board -- but note it
// gets there the expensive way: SourceabilityPage assembles the entire sourcing
// read model (four queries, three sorts, the unlock panel) and this reads one
// derived map out of it. Only LoadClaims and ActiveStyles are actually needed. A
// narrower engine accessor would drop two queries from every kiosk poll; it is
// left alone here because it is an engine change, not a handler one.
func (h *Handlers) activeStylePayloads() map[string]bool {
	out := make(map[string]bool)
	sp, err := h.engine.SourceabilityPage()
	if err != nil {
		return out
	}
	for _, p := range sp.Processes {
		if p.RunningStyle == "" {
			continue
		}
		for _, st := range p.Styles {
			if st.StyleID != p.RunningStyle {
				continue
			}
			for _, c := range st.Claims {
				out[c.Payload] = true
			}
			break
		}
	}
	return out
}

// transitRow is one bin currently on a robot, as the node-report kiosk renders
// it. Package-level because both loader layouts emit it.
type transitRow struct {
	PayloadCode  string `json:"payload_code"`
	DestNode     string `json:"dest_node"`
	SourceNode   string `json:"source_node,omitempty"`
	RobotID      string `json:"robot_id,omitempty"`
	UOPRemaining int    `json:"uop_remaining"`
	IsEmpty      bool   `json:"is_empty"`
	IsPartial    bool   `json:"is_partial"`
}

// transitRows builds the in-flight half of the node report: every non-retired
// bin at _TRANSIT that this loader cares about, with the destination, source
// and robot read off the order that claims it (maps keyed by order id).
// PIN: TestApiDashboardNodeReport_TransitReadsTheClaimingOrder
//
// payloadSet is "this loader's payloads" (the configured list for a shared
// window, the home rows' payloads for dedicated positions). loaderNodes scopes
// it: a trip shows only when its destination or source is one of the loader's
// own nodes, and a transit bin no order claims shows nowhere.
// PIN: TestApiDashboardNodeReport_TransitScopesToTheLoadersOwnNodes
func (h *Handlers) transitRows(allBins []*domain.Bin, payloadSet map[string]bool, loaderNodes map[string]bool) []transitRow {
	activeOrders, _ := h.engine.OrderService().ListActiveOrders()
	// KEYED BY ORDER ID, which is what reads it -- see the note above.
	orderDest := make(map[int64]string, len(activeOrders))
	orderRobot := make(map[int64]string, len(activeOrders))
	orderSource := make(map[int64]string, len(activeOrders))
	for _, o := range activeOrders {
		if o.DeliveryNode != "" {
			orderDest[o.ID] = o.DeliveryNode
			orderRobot[o.ID] = o.RobotID
		}
		if o.SourceNode != "" {
			orderSource[o.ID] = o.SourceNode
		}
	}

	transit := make([]transitRow, 0)
	for _, b := range allBins {
		if b.Status == "retired" {
			continue
		}
		if b.NodeName != domain.TransitNodeName {
			continue
		}
		dest := ""
		robot := ""
		source := ""
		isEmpty := b.PayloadCode == ""
		isPartial := false
		if b.ClaimedBy != nil {
			dest = orderDest[*b.ClaimedBy]
			source = orderSource[*b.ClaimedBy]
			robot = orderRobot[*b.ClaimedBy]
		}
		if !isEmpty && b.Stocked() && b.UOPCapacity > 0 && b.UOPRemaining < b.UOPCapacity {
			isPartial = true
		}
		outbound := !isEmpty && !isPartial && payloadSet[b.PayloadCode]
		returnTrip := isEmpty || isPartial
		if !outbound && !returnTrip {
			continue
		}
		// THE SCOPING QUESTION, asked after the content filters: is this trip
		// one of this loader's? A destination or source naming one of the
		// loader's own nodes is what makes it so - full bins ARRIVING
		// (unloader) or DEPARTING (a produce loader's windows), and the
		// empty/partial returns either way.
		inbound := dest != "" && loaderNodes[dest]
		outgoing := source != "" && loaderNodes[source]
		if !inbound && !outgoing {
			continue
		}
		transit = append(transit, transitRow{
			PayloadCode:  b.PayloadCode,
			DestNode:     dest,
			SourceNode:   source,
			RobotID:      robot,
			UOPRemaining: b.UOPRemaining,
			IsEmpty:      isEmpty,
			IsPartial:    isPartial,
		})
	}
	return transit
}

// apiDashboardNodeReport returns the live bin state for every node in the
// loader referenced by a node-report dashboard's config_json. Public: the
// chromeless kiosk reads it.
func (h *Handlers) apiDashboardNodeReport(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		h.jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	d, err := h.engine.DashboardService().Get(id)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if d == nil {
		h.jsonError(w, "dashboard not found", http.StatusNotFound)
		return
	}

	var cfg struct {
		LoaderID int64 `json:"loader_id"`
		// Rows overrides what each row is: "positions" (one per loader home)
		// or "payloads" (one per bound payload). Empty, the stored default,
		// follows the loader's layout; the operator configuring the wall
		// chooses the grain. An unrecognised value falls back to the layout
		// default, so a stale hand-edited config renders the ordinary view.
		Rows string `json:"rows"`
	}
	if err := json.Unmarshal(d.Config, &cfg); err != nil || cfg.LoaderID == 0 {
		h.jsonError(w, "dashboard config missing loader_id", http.StatusBadRequest)
		return
	}

	svc := h.engine.LoaderService()
	loader, err := svc.Get(cfg.LoaderID)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if loader == nil {
		h.jsonError(w, "loader not found", http.StatusNotFound)
		return
	}

	nodeSvc := h.engine.NodeService()

	activeStylePayloads := h.activeStylePayloads()

	// The EFFECTIVE grain: the config's override, else the layout's natural
	// answer (shared_window thinks in parts, dedicated_positions in places).
	// Shipped to the kiosk as "rows" so the JS's column shapes key on what
	// actually rendered rather than re-deriving it from the layout string.
	grain := cfg.Rows
	if grain != "positions" && grain != "payloads" {
		if loader.Layout == "shared_window" {
			grain = "payloads"
		} else {
			grain = "positions"
		}
	}

	resp := map[string]any{
		"loader_name": loader.Name,
		"layout":      loader.Layout,
		"rows":        grain,
	}

	var ok bool
	if grain == "payloads" {
		ok = h.nodeReportSharedWindow(w, resp, svc, nodeSvc, cfg.LoaderID, activeStylePayloads)
	} else {
		ok = h.nodeReportPositions(w, resp, svc, nodeSvc, cfg.LoaderID, activeStylePayloads)
	}
	if !ok {
		return
	}

	// Each payload's UOP ratio above 1, so the kiosk shows a count in UoP with
	// its parts beside it. Absent at a ratio-1 plant: the
	// answer is what it was.
	if ratios, err := h.engine.PayloadService().UOPRatios(); err != nil {
		log.Printf("node report: payload ratios: %v", err)
	} else if len(ratios) > 0 {
		resp["uop_ratios"] = ratios
	}

	w.Header().Set("Cache-Control", "no-store")
	h.jsonOK(w, resp)
}

// nodeReportSharedWindow fills the node report for a loader whose windows are
// not fixed to a part: one row per configured payload, located by finding that
// payload's bin in storage. Reports false when it has already written an error.
func (h *Handlers) nodeReportSharedWindow(
	w http.ResponseWriter, resp map[string]any, svc *service.LoaderService,
	nodeSvc *service.NodeService, loaderID int64, activeStylePayloads map[string]bool,
) bool {
	// A dedicated loader names its parts on its homes, not in the payload
	// bindings, and the dashboard's rows override can reach this branch for
	// one: the service falls back to the homes' pinned payload codes, so the
	// wall does not read "no payloads configured" against a payload map.
	payloads, pErr := svc.PayloadsOrHomes(loaderID)
	if pErr != nil {
		h.jsonError(w, pErr.Error(), http.StatusInternalServerError)
		return false
	}
	resp["payloads_count"] = len(payloads)
	allBins, bErr := h.engine.BinService().ListBins()
	if bErr != nil {
		h.jsonError(w, bErr.Error(), http.StatusInternalServerError)
		return false
	}
	allNodes, _ := nodeSvc.ListNodes()
	nodeParent := make(map[string]string, len(allNodes))
	nodeTypeByName := make(map[string]string, len(allNodes))
	for _, n := range allNodes {
		if n.ParentName != "" {
			nodeParent[n.Name] = n.ParentName
		}
		nodeTypeByName[n.Name] = n.NodeTypeCode
	}
	binByPayload := make(map[string]*domain.Bin, len(allBins))
	for i := range allBins {
		b := allBins[i]
		if b.PayloadCode != "" && b.Status != "retired" {
			if nodeTypeByName[b.NodeName] != protocol.NodeClassSTOR {
				continue
			}
			if _, exists := binByPayload[b.PayloadCode]; !exists {
				binByPayload[b.PayloadCode] = b
			}
		}
	}
	rows := make([]payloadRow, 0, len(payloads))
	for _, p := range payloads {
		row := payloadRow{PayloadCode: p.PayloadCode, IsActiveStyle: activeStylePayloads[p.PayloadCode]}
		if b, ok := binByPayload[p.PayloadCode]; ok {
			row.Occupied = true
			row.UOPRemaining = b.UOPRemaining
			row.NodeName = b.NodeName
			row.GroupName = nodeParent[b.NodeName]
		}
		rows = append(rows, row)
	}
	resp["rows"] = rows
	payloadSet := make(map[string]bool, len(payloads))
	for _, p := range payloads {
		payloadSet[p.PayloadCode] = true
	}
	// The loader's own nodes, for the transit bar's scoping: the windows
	// (homes) this loader serves, by name - the same set in either grain,
	// because scoping is about PLACES, not about what a row is.
	homes, hErr := svc.Homes(loaderID)
	if hErr != nil {
		h.jsonError(w, hErr.Error(), http.StatusInternalServerError)
		return false
	}
	nodeNameByID := make(map[int64]string, len(allNodes))
	for _, n := range allNodes {
		nodeNameByID[n.ID] = n.Name
	}
	loaderNodes := make(map[string]bool, len(homes))
	for _, hm := range homes {
		if name := nodeNameByID[hm.PositionNodeID]; name != "" {
			loaderNodes[name] = true
		}
	}
	resp["transit"] = h.transitRows(allBins, payloadSet, loaderNodes)
	return true
}

// nodeReportPositions fills the node report for a loader with dedicated home
// positions: one row per home, located by what is parked on it. Reports false
// when it has already written an error.
func (h *Handlers) nodeReportPositions(
	w http.ResponseWriter, resp map[string]any, svc *service.LoaderService,
	nodeSvc *service.NodeService, loaderID int64, activeStylePayloads map[string]bool,
) bool {
	homes, err := svc.Homes(loaderID)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	// Two reads for the board, not two per home: GetNode and ListBinsByNode
	// batched, as the shared-window branch batches them, on a poll endpoint a
	// kiosk hits continuously.
	homeNodeIDs := make([]int64, 0, len(homes))
	for _, hm := range homes {
		homeNodeIDs = append(homeNodeIDs, hm.PositionNodeID)
	}
	allNodes, hnErr := nodeSvc.ListNodes()
	if hnErr != nil {
		h.jsonError(w, hnErr.Error(), http.StatusInternalServerError)
		return false
	}
	nodeByID := make(map[int64]*domain.Node, len(allNodes))
	for _, n := range allNodes {
		nodeByID[n.ID] = n
	}
	homeBins, hbErr := nodeSvc.ListBinsByNodes(homeNodeIDs)
	if hbErr != nil {
		h.jsonError(w, hbErr.Error(), http.StatusInternalServerError)
		return false
	}
	binsByNode := make(map[int64][]*domain.Bin, len(homeNodeIDs))
	for _, b := range homeBins {
		if b.NodeID != nil {
			binsByNode[*b.NodeID] = append(binsByNode[*b.NodeID], b)
		}
	}

	rows := make([]nodeRow, 0, len(homes))
	for _, hm := range homes {
		node := nodeByID[hm.PositionNodeID]
		if node == nil {
			continue
		}
		row := nodeRow{NodeName: node.Name}
		if node.ParentName != "" {
			row.GroupName = node.ParentName
		}
		for _, b := range binsByNode[hm.PositionNodeID] {
			if b.PayloadCode != "" && b.Status != "retired" {
				row.Occupied = true
				row.PayloadCode = b.PayloadCode
				row.UOPRemaining = b.UOPRemaining
				break
			}
		}
		if row.PayloadCode == "" && hm.PayloadCode != "" {
			row.PayloadCode = hm.PayloadCode
		}
		row.IsActiveStyle = activeStylePayloads[row.PayloadCode]
		rows = append(rows, row)
	}
	resp["homes_count"] = len(homes)
	resp["rows"] = rows

	// A read failure here used to be swallowed, so the kiosk rendered an
	// empty transit panel with HTTP 200 -- indistinguishable from "nothing
	// is in transit". The sibling branch 500s on the same call.
	allBins, bErr := h.engine.BinService().ListBins()
	if bErr != nil {
		h.jsonError(w, bErr.Error(), http.StatusInternalServerError)
		return false
	}
	payloadSet := make(map[string]bool, len(rows))
	for _, r := range rows {
		if r.PayloadCode != "" {
			payloadSet[r.PayloadCode] = true
		}
	}
	loaderNodes := make(map[string]bool, len(homes))
	for _, hm := range homes {
		if node := nodeByID[hm.PositionNodeID]; node != nil {
			loaderNodes[node.Name] = true
		}
	}
	resp["transit"] = h.transitRows(allBins, payloadSet, loaderNodes)
	return true
}
