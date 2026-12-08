package www

import (
	"errors"
	"fmt"
	"log"
	"net/http"

	"shingo/protocol"
	"shingocore/engine"
	"shingocore/service"
)

// loaderWriteStatus maps a loader write failure to its HTTP status. A refused
// CONFIGURATION is the caller's mistake and gets 400 with the reason; anything
// else is ours and stays 500. Without this a rejected config reads as "the
// server broke", which is the opposite of what the rejection is for.
func loaderWriteStatus(err error) int {
	if errors.Is(err, service.ErrConsumeThreshold) || errors.Is(err, service.ErrAcceptPartialsProduce) ||
		errors.Is(err, service.ErrAcceptPartialsPartialHome) ||
		errors.Is(err, service.ErrAutoPushProduce) || errors.Is(err, service.ErrWindowInAnotherGroup) ||
		errors.Is(err, service.ErrQuotaBare) || errors.Is(err, service.ErrInboundSourceUnresolved) ||
		errors.Is(err, service.ErrUnknownEdge) || errors.Is(err, service.ErrNotAWindowOf) || drainRefusal(err) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// drainRefusal reports whether err is a drain box refused where it cannot hold
// (service/loader_drains.go).
func drainRefusal(err error) bool {
	return errors.Is(err, service.ErrDrainProduce) || errors.Is(err, service.ErrDrainNoSource) ||
		errors.Is(err, service.ErrDrainTwoStage) || errors.Is(err, service.ErrDrainIntoItsSource) ||
		errors.Is(err, service.ErrDrainDedicatedLayout) ||
		errors.Is(err, service.ErrNotDrainable)
}

// Loader-config write API (loader refactor: Core authors the bin_loaders
// aggregate). Mirrors handlers_nodegroup.go — parse → LoaderService call →
// jsonOK. Handlers stay store-free (depguard): they pass primitives to the
// service, which constructs the aggregate rows, re-derives demand_registry, and
// nudges the threshold monitor; the Edge re-pulls LoaderInfos on its next
// node-list sync.

// apiCreateLoader creates a loader (shared_window/auto default in the service).
func (h *Handlers) apiCreateLoader(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string `json:"name"`
		Role          string `json:"role"`
		Layout        string `json:"layout"`
		Replenishment string `json:"replenishment"`
		OutboundDest  string `json:"outbound_dest"`
		InboundSource string `json:"inbound_source"`
		// FunnelWindows is the form's FIRST question — "Single window" versus
		// "Multi window". The client has always sent it on create; this struct
		// had no field for it, so it decoded into nothing and every loader was
		// created spread. Absent still means spread, which is what every loader
		// at every plant is today and what an older client sends.
		FunnelWindows bool `json:"funnel_windows"`
		// The settings the edit form has always had, asked at create too, so a
		// loader is set up in one pass. Absent reads as false, as on update.
		AcceptPartials bool `json:"accept_partials"`
		AutoPush       bool `json:"auto_push"`
		// FedDirectly: fed straight from a process; the inbound source is
		// stored blank. Absent reads as false.
		FedDirectly bool `json:"fed_directly"`
		// PulledDirectly: the carriers this loader finishes are pulled straight
		// off its windows by the process; the outbound is stored blank. Refused
		// on a stage 1 only.
		PulledDirectly bool `json:"pulled_directly"`
		// DrainStates: the part-less carrier states an unloader drains from
		// its inbound source (the four drain boxes). Absent drains nothing.
		DrainStates []protocol.CarrierState `json:"drain_states"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.Name == "" || req.Role == "" {
		h.jsonError(w, "name and role are required", http.StatusBadRequest)
		return
	}
	id, err := h.engine.LoaderService().CreateLoader(service.LoaderCreate{
		Name: req.Name, Role: req.Role, Layout: req.Layout, Replenishment: req.Replenishment,
		OutboundDest: req.OutboundDest, InboundSource: req.InboundSource, FunnelWindows: req.FunnelWindows,
		AcceptPartials: req.AcceptPartials, AutoPush: req.AutoPush, FedDirectly: req.FedDirectly, PulledDirectly: req.PulledDirectly,
		Drains: req.DrainStates,
	})
	if err != nil {
		h.jsonError(w, "create loader: "+err.Error(), loaderWriteStatus(err))
		return
	}
	h.jsonOK(w, map[string]any{"id": id, "name": req.Name})
}

// apiCreateTwoStageLoader creates a two-stage unloader: both stages and the
// link that makes them one unloader. Nothing about placement — the windows,
// where fulls come from and where carts wait are set on the box afterwards
// through the loader update and add-home endpoints, and where stage 1 sends a
// cart is derived from stage 2 (service/loader_two_stage.go).
func (h *Handlers) apiCreateTwoStageLoader(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name           string `json:"name"`
		AcceptPartials bool   `json:"accept_partials"`
		AutoPush       bool   `json:"auto_push"`
		// DrainStates is refused when it names any state: neither half of a
		// pair drains. Absent, as the page sends it, is nothing.
		DrainStates []protocol.CarrierState `json:"drain_states"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.Name == "" {
		h.jsonError(w, "name is required", http.StatusBadRequest)
		return
	}
	s1, s2, err := h.engine.LoaderService().CreateTwoStage(service.TwoStageCreate{
		Name: req.Name, AcceptPartials: req.AcceptPartials, AutoPush: req.AutoPush, Drains: req.DrainStates,
	})
	if err != nil {
		h.jsonError(w, "create two-stage unloader: "+err.Error(), loaderWriteStatus(err))
		return
	}
	h.jsonOK(w, map[string]any{"id": s1, "stage2_id": s2, "name": req.Name})
}

// apiUpdateLoader edits a loader's mutable fields (name + flow endpoints). role + core_node are the identity and are not editable here.
func (h *Handlers) apiUpdateLoader(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID            int64  `json:"id"`
		Name          string `json:"name"`
		Layout        string `json:"layout"`
		Replenishment string `json:"replenishment"`
		OutboundDest  string `json:"outbound_dest"`
		InboundSource string `json:"inbound_source"`
		FunnelWindows bool   `json:"funnel_windows"`
		// AcceptPartials: an unloader may be fed partly drained carriers.
		// Absent reads as false, which keeps the full-carrier rule.
		AcceptPartials bool `json:"accept_partials"`
		// AutoPush: an unloader re-pulls its next full when a window frees.
		// Absent reads as false, which is today's behaviour.
		AutoPush bool `json:"auto_push"`
		// FedDirectly: fed straight from a process; the inbound source is
		// stored blank. Absent reads as false.
		FedDirectly bool `json:"fed_directly"`
		// PulledDirectly: the carriers this loader finishes are pulled straight
		// off its windows by the process; the outbound is stored blank. Refused
		// on a stage 1 only.
		PulledDirectly bool `json:"pulled_directly"`
		// HoldLoaded: a stage-2 loader's toggle - a bin loaded onto a carrier
		// at one of its windows holds until the operator pushes it (or the
		// dwell expires). Produce only; refused on a consume loader.
		HoldLoaded bool `json:"hold_loaded"`
		// DwellMinutes is HoldLoaded's safety net, in minutes. Zero reads as
		// the default (5).
		DwellMinutes int `json:"dwell_minutes"`
		// BoardHidesIdle / BoardShowsAllParts: how the station's Edge board
		// draws. A full-row write like the rest: absent reads as false.
		BoardHidesIdle     bool `json:"board_hides_idle"`
		BoardShowsAllParts bool `json:"board_shows_all_parts"`
		// NoClearPartials: the Clear partials switch, off. Absent reads as
		// false, which keeps the clear on.
		NoClearPartials bool `json:"no_clear_partials"`
		// StationUID: the Edge that works the station, by its station uid.
		// A full-row write like the rest: absent picks no Edge, so the page
		// sends the stored uid back with every other setting.
		StationUID string `json:"station_uid"`
		// DrainStates: the drain boxes, as the set of carrier states ticked.
		// A full-row write like the rest: absent drains nothing, so the page
		// sends the stored set back with every other setting.
		DrainStates []protocol.CarrierState `json:"drain_states"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.ID == 0 || req.Name == "" {
		h.jsonError(w, "id and name are required", http.StatusBadRequest)
		return
	}
	if err := h.orchestration.SaveLoader(service.LoaderUpdate{
		ID: req.ID, Name: req.Name, Layout: req.Layout, Replenishment: req.Replenishment,
		OutboundDest: req.OutboundDest, InboundSource: req.InboundSource,
		FunnelWindows:  req.FunnelWindows,
		AcceptPartials: req.AcceptPartials, AutoPush: req.AutoPush, FedDirectly: req.FedDirectly, PulledDirectly: req.PulledDirectly,
		HoldLoaded: req.HoldLoaded, DwellMinutes: req.DwellMinutes,
		BoardHidesIdle: req.BoardHidesIdle, BoardShowsAllParts: req.BoardShowsAllParts,
		NoClearPartials: req.NoClearPartials,
		StationUID:      req.StationUID,
		Drains:          req.DrainStates,
	}); err != nil {
		h.jsonError(w, "update loader: "+err.Error(), loaderWriteStatus(err))
		return
	}
	h.jsonSuccess(w)
}

// apiSetLoaderPayload assigns/updates a shared_window payload binding + threshold.
func (h *Handlers) apiSetLoaderPayload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoaderID     int64  `json:"loader_id"`
		PayloadCode  string `json:"payload_code"`
		UOPThreshold int    `json:"uop_threshold"`
		// Source is how the threshold was reached, for its audit row:
		// "calculated" when the /inventory page applied the calculator's
		// suggestion as it stood; anything else records "manual".
		Source string `json:"source"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.LoaderID == 0 || req.PayloadCode == "" {
		h.jsonError(w, "loader_id and payload_code are required", http.StatusBadRequest)
		return
	}
	if msg := thresholdRefusal(req.UOPThreshold); msg != "" {
		h.jsonError(w, msg, http.StatusBadRequest)
		return
	}
	by := service.ThresholdBy{Actor: h.getUsername(r), Source: req.Source}
	if err := h.engine.LoaderService().SetPayload(req.LoaderID, req.PayloadCode, req.UOPThreshold, by); err != nil {
		h.jsonError(w, "set payload: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiListBinTypes returns the carrier-type catalog, for the pickers that let an
// operator declare a loader's mix and a window's Allowed Bin Types. Read-only.
func (h *Handlers) apiListBinTypes(w http.ResponseWriter, r *http.Request) {
	types, err := h.engine.BinService().ListBinTypes()
	if err != nil {
		h.jsonError(w, "list bin types: "+err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(types))
	for _, t := range types {
		out = append(out, map[string]any{"id": t.ID, "code": t.Code, "description": t.Description, "bare": t.Bare})
	}
	h.jsonOK(w, map[string]any{"bin_types": out})
}

// apiSetLoaderQuota declares how many carriers of one bin type a loader wants.
func (h *Handlers) apiSetLoaderQuota(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoaderID  int64 `json:"loader_id"`
		BinTypeID int64 `json:"bin_type_id"`
		Want      int   `json:"want"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.LoaderID == 0 || req.BinTypeID == 0 {
		h.jsonError(w, "loader_id and bin_type_id are required", http.StatusBadRequest)
		return
	}
	if req.Want < 0 {
		h.jsonError(w, "want must be 0 or more", http.StatusBadRequest)
		return
	}
	if err := h.engine.LoaderService().SetQuota(req.LoaderID, req.BinTypeID, req.Want); err != nil {
		h.jsonError(w, "set quota: "+err.Error(), loaderWriteStatus(err))
		return
	}
	h.jsonSuccess(w)
}

// apiRemoveLoaderQuota drops one line of a loader's declared carrier mix.
func (h *Handlers) apiRemoveLoaderQuota(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoaderID  int64 `json:"loader_id"`
		BinTypeID int64 `json:"bin_type_id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.LoaderID == 0 || req.BinTypeID == 0 {
		h.jsonError(w, "loader_id and bin_type_id are required", http.StatusBadRequest)
		return
	}
	if err := h.engine.LoaderService().RemoveQuota(req.LoaderID, req.BinTypeID); err != nil {
		h.jsonError(w, "remove quota: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiSetWindowBinTypes replaces what one window can physically take: its node's
// Allowed Bin Types, the window's one carrier list
// (LoaderService.SetWindowBinTypes). An empty list means it takes anything (or
// its group's list). Audited as the nodes page's save audits the same two
// values, and announced as that save announces a node change.
func (h *Handlers) apiSetWindowBinTypes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoaderID       int64   `json:"loader_id"`
		PositionNodeID int64   `json:"position_node_id"`
		BinTypeIDs     []int64 `json:"bin_type_ids"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.LoaderID == 0 || req.PositionNodeID == 0 {
		h.jsonError(w, "loader_id and position_node_id are required", http.StatusBadRequest)
		return
	}
	before := h.nodeAssignmentSnapshot(req.PositionNodeID)
	if err := h.engine.LoaderService().SetWindowBinTypes(req.LoaderID, req.PositionNodeID, req.BinTypeIDs); err != nil {
		h.jsonError(w, "set window bin types: "+err.Error(), loaderWriteStatus(err))
		return
	}
	h.auditNodeAssignments(req.PositionNodeID, before)
	if n, err := h.engine.NodeService().GetNode(req.PositionNodeID); err == nil && n != nil {
		h.engine.EventBus().Emit(engine.Event{Type: engine.EventNodeUpdated, Payload: engine.NodeUpdatedEvent{
			NodeID: n.ID, NodeName: n.Name, Action: "updated",
		}})
	}
	h.jsonSuccess(w)
}

// apiSetLoaderHome assigns/updates a dedicated position (one payload per node) + threshold.
func (h *Handlers) apiSetLoaderHome(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoaderID       int64  `json:"loader_id"`
		PositionNodeID int64  `json:"position_node_id"`
		PayloadCode    string `json:"payload_code"`
		HomeKind       string `json:"home_kind"` // "" / home / buffer (zone the tile dropped into)
		UOPThreshold   int    `json:"uop_threshold"`
		Source         string `json:"source"` // as on apiSetLoaderPayload
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	// payload_code is optional: the grid-drag adds the position first (empty
	// payload) and the operator assigns its payload afterward via the picker.
	// home_kind is optional too: absent → home (the store normalises it).
	if req.LoaderID == 0 || req.PositionNodeID == 0 {
		h.jsonError(w, "loader_id and position_node_id are required", http.StatusBadRequest)
		return
	}
	if msg := thresholdRefusal(req.UOPThreshold); msg != "" {
		h.jsonError(w, msg, http.StatusBadRequest)
		return
	}
	by := service.ThresholdBy{Actor: h.getUsername(r), Source: req.Source}
	if err := h.engine.LoaderService().SetHome(req.LoaderID, req.PositionNodeID, req.PayloadCode, req.HomeKind, req.UOPThreshold, by); err != nil {
		h.jsonError(w, "set home: "+err.Error(), loaderWriteStatus(err))
		return
	}
	h.jsonSuccess(w)
}

// apiRemoveLoaderHome clears a dedicated position (grid-drag "×" on a member).
func (h *Handlers) apiRemoveLoaderHome(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoaderID       int64 `json:"loader_id"`
		PositionNodeID int64 `json:"position_node_id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.LoaderID == 0 || req.PositionNodeID == 0 {
		h.jsonError(w, "loader_id and position_node_id are required", http.StatusBadRequest)
		return
	}
	if err := h.engine.LoaderService().RemoveHome(req.LoaderID, req.PositionNodeID); err != nil {
		h.jsonError(w, "remove home: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiReorderLoaderHomes rewrites the dedicated-position order (grid-drag reorder).
func (h *Handlers) apiReorderLoaderHomes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoaderID   int64   `json:"loader_id"`
		OrderedIDs []int64 `json:"ordered_ids"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.LoaderID == 0 {
		h.jsonError(w, "loader_id is required", http.StatusBadRequest)
		return
	}
	if err := h.engine.LoaderService().ReorderHomes(req.LoaderID, req.OrderedIDs); err != nil {
		h.jsonError(w, "reorder homes: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiRemoveLoaderPayload drops a shared_window payload binding (chip "×").
func (h *Handlers) apiRemoveLoaderPayload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LoaderID    int64  `json:"loader_id"`
		PayloadCode string `json:"payload_code"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.LoaderID == 0 || req.PayloadCode == "" {
		h.jsonError(w, "loader_id and payload_code are required", http.StatusBadRequest)
		return
	}
	if err := h.engine.LoaderService().RemovePayload(req.LoaderID, req.PayloadCode); err != nil {
		h.jsonError(w, "remove payload: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiDeleteLoader archives a loader (LoaderService.Delete; a two-stage pair as
// one), releases what it held, its positions, part rows and carrier mix
// (loaders.DeleteLoader), and drops the groups Core kept for it. The loader's
// row stays, archived, for its history. A group a claim or another live loader
// names keeps its loader: 409, naming them, and nothing written.
func (h *Handlers) apiDeleteLoader(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID int64 `json:"id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.ID == 0 {
		h.jsonError(w, "id is required", http.StatusBadRequest)
		return
	}
	if err := h.engine.LoaderService().Delete(req.ID); err != nil {
		// A group a claim or another loader names keeps its loader: a refusal
		// the plant acts on, as at the group delete's doors.
		h.jsonError(w, "delete loader: "+err.Error(), groupDeleteRefusalStatus(err))
		return
	}
	h.jsonSuccess(w)
}

// apiListLoaders returns every loader with its payloads + homes (the Nodes-page
// Create-Loader panel + the Inventory threshold view). Uses only service return
// values, naming no store types, so the handler stays store-free.
func (h *Handlers) apiListLoaders(w http.ResponseWriter, _ *http.Request) {
	svc := h.engine.LoaderService()
	ls, err := svc.List()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Each loader's Edge by its display name, from one registry read for the
	// whole list, and none when no loader names an Edge.
	var edgeNames map[string]string
	for _, l := range ls {
		if l.StationUID != "" {
			edgeNames = h.edgeDisplayNames("loader list")
			break
		}
	}
	out := make([]map[string]any, 0, len(ls))
	for _, l := range ls {
		payloads, _ := svc.Payloads(l.ID)
		homes, _ := svc.Homes(l.ID)
		// The carrier mix (`quota`) and each window's Allowed Bin Types: the
		// screen that edits them reads this list. Both encode as null when
		// empty; the caller treats null and empty the same, and building an
		// empty one would import the store type into a handler.
		quota, _ := svc.Quotas(l.ID)
		windowBinTypes, _ := svc.WindowBinTypes(l.ID)
		out = append(out, map[string]any{
			"loader": l, "payloads": payloads, "homes": homes,
			"quota": quota, "window_bin_types": windowBinTypes,
			// The positions the loader's group leaves out, each standing in
			// another group, with what to do next: the page says
			// each under the station's name until the plant has moved it.
			"left_out": leftOutRows(svc.LeftOut(l)),
			// Whether a drain box may be ticked here, as the save would answer
			// (LoaderService.DrainAllowed): the page draws the boxes from it.
			"drain_allowed": svc.DrainAllowed(l),
			// The display name of the Edge the loader names (its
			// station_uid); blank when it names none, or the registry
			// has no name for it.
			"edge_display_name": edgeNames[l.StationUID],
		})
	}
	h.jsonOK(w, map[string]any{"loaders": out})
}

// leftOutRow is one position the loader's group leaves out, as the loaders
// page says it: the node, the group it stands in, and the sentence that says
// what to do next (service.LeftOut.Message).
type leftOutRow struct {
	Node    string `json:"node"`
	Group   string `json:"group"`
	Message string `json:"message"`
}

// leftOutRows is a loader's positions its group leaves out
// (LoaderService.LeftOut) as the page draws them; none (an empty list) for a
// loader with none. A failed read is logged and lists none, so the rest of the
// list still answers.
func leftOutRows(out []service.LeftOut, err error) []leftOutRow {
	if err != nil {
		log.Printf("loader list: %v", err)
	}
	rows := make([]leftOutRow, 0, len(out))
	for _, o := range out {
		rows = append(rows, leftOutRow{Node: o.Node, Group: o.Group, Message: o.Message()})
	}
	return rows
}

// edgeDisplayNames maps each enrolled Edge's station uid to its display name,
// from one registry read. A failed read is logged and maps nothing, so a list
// naming Edges beside its rows still answers, without the names.
func (h *Handlers) edgeDisplayNames(what string) map[string]string {
	edges, err := h.engine.NodeService().ListEdges()
	if err != nil {
		log.Printf("%s: list edges: %v (listed with no Edge names)", what, err)
		return nil
	}
	names := make(map[string]string, len(edges))
	for _, e := range edges {
		names[e.StationUID] = e.DisplayName
	}
	return names
}

// apiCalculateThreshold runs the ported lead-time calculator over a lookback
// window and returns suggested thresholds + a confidence score, for the
// /inventory row's calculator modal (Recalculate, with a typed cycle).
func (h *Handlers) apiCalculateThreshold(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CoreNodeName   string  `json:"core_node_name"`
		PayloadCode    string  `json:"payload_code"`
		Days           int     `json:"days"`
		SafetyFactor   float64 `json:"safety_factor"`
		CycleSeconds   float64 `json:"cycle_seconds"`
		BinCapacityUOP int     `json:"bin_capacity_uop"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.PayloadCode == "" {
		h.jsonError(w, "payload_code is required", http.StatusBadRequest)
		return
	}
	res, err := h.engine.CalculatorService().CalculateDays(req.CoreNodeName, req.PayloadCode,
		req.Days, req.SafetyFactor, req.CycleSeconds, req.BinCapacityUOP)
	if err != nil {
		h.jsonError(w, "calculate: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, res)
}

// thresholdRefusal is the refill threshold's own refusal at both doors that
// set one (set-payload, set-home): a count, 0 or more. "" when n is 0 or more.
// Inventory's box refuses a negative before it posts; this is the door's own
// check.
// PIN: TestThresholdRefusal
func thresholdRefusal(n int) string {
	if n >= 0 {
		return ""
	}
	return fmt.Sprintf("A refill threshold is a count, 0 or more; %d is out of range", n)
}
