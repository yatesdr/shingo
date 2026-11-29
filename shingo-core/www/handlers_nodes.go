package www

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"

	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/service"
)

// nodeNeedsAName is the two form doors' answer to a node with no name (docket
// B2): the store refuses one (service.IsNodeNameBlank), and a person fixes the
// request by sending one.
const nodeNeedsAName = "A node needs a name: the fleet, the stations and every order know a node by it."

// parseNodeAssignments pulls the station + bin-type selections out of
// an HTTP form into the shape NodeService.ApplyAssignments expects.
func parseNodeAssignments(r *http.Request) service.NodeAssignments {
	a := service.NodeAssignments{
		StationMode: r.FormValue("station_mode"),
		Stations:    r.Form["stations"],
		BinTypeMode: r.FormValue("bin_type_mode"),
	}
	for _, s := range r.Form["bin_type_ids"] {
		if id, err := strconv.ParseInt(s, 10, 64); err == nil {
			a.BinTypeIDs = append(a.BinTypeIDs, id)
		}
	}
	return a
}
func (h *Handlers) apiListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := h.engine.NodeService().ListNodes()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, nodes)
}
func (h *Handlers) apiNodePayloads(w http.ResponseWriter, r *http.Request) {
	id, ok := h.parseIDParam(w, r, "id")
	if !ok {
		return
	}
	bins, err := h.engine.NodeService().ListBinsByNode(id)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, bins)
}
func (h *Handlers) apiNodeState(w http.ResponseWriter, r *http.Request) {
	states, err := h.engine.NodeService().ListNodeStates()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, states)
}

// apiLaneWaiting reports how many robots are dwelling at a lane's waiting point.
//
// It exists for one sentence in the UI: clearing a lane's mark while robots are
// waiting at it has to say how many, because that is the difference between an
// edit and an interruption. The count comes from the evaluator's own derivation
// (Dispatcher.GateStagedCount), so the number the human is shown is the number
// the machine is acting on.
func (h *Handlers) apiLaneWaiting(w http.ResponseWriter, r *http.Request) {
	// GROUP FIRST, because the waiting spots are the group's and clearing them
	// stands down every lane in the block. A confirmation scoped to one lane
	// would quote a number far smaller than the interruption it is about to
	// cause, which is worse than not asking: the person reads it and proceeds.
	if groupID, err := strconv.ParseInt(r.URL.Query().Get("group_id"), 10, 64); err == nil && groupID != 0 {
		n, cErr := h.engine.Dispatcher().GroupGateStagedCount(groupID)
		if cErr != nil {
			h.jsonError(w, cErr.Error(), http.StatusInternalServerError)
			return
		}
		h.jsonOK(w, map[string]any{"waiting": n})
		return
	}
	laneID, err := strconv.ParseInt(r.URL.Query().Get("lane_id"), 10, 64)
	if err != nil || laneID == 0 {
		h.jsonError(w, "lane_id or group_id is required", http.StatusBadRequest)
		return
	}
	n, err := h.engine.Dispatcher().GateStagedCount(laneID)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, map[string]any{"waiting": n})
}

// apiLaneGatePoints lists a group's lanes with the waiting point each one has.
//
// One call for the whole section. The alternative — the picker fetching each
// lane's detail to read one property — is fifteen requests on modal open at the
// seeded plant and more at a real one, for a value that is one column.
func (h *Handlers) apiLaneGatePoints(w http.ResponseWriter, r *http.Request) {
	groupID, err := strconv.ParseInt(r.URL.Query().Get("group_id"), 10, 64)
	if err != nil || groupID == 0 {
		h.jsonError(w, "group_id is required", http.StatusBadRequest)
		return
	}
	children, err := h.engine.NodeService().ListChildNodes(groupID)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	type laneGate struct {
		LaneID int64  `json:"lane_id"`
		Name   string `json:"name"`
		Point  string `json:"point"`
	}
	out := make([]laneGate, 0, len(children))
	for _, c := range children {
		if c == nil || c.NodeTypeCode != protocol.NodeClassLANE {
			continue
		}
		out = append(out, laneGate{
			LaneID: c.ID,
			Name:   c.Name,
			Point:  h.engine.NodeService().GetNodeProperty(c.ID, dispatch.PropLaneGatePoint),
		})
	}
	// THE GROUP'S OWN LIST, in the same call, because it is the primary control
	// now and the per-lane rows are the legacy override beside it. Two calls
	// would let the section render the overrides before the thing they override.
	h.jsonOK(w, map[string]any{
		"lanes":             out,
		"group_wait_points": h.engine.NodeService().GetNodeProperty(groupID, dispatch.PropGroupWaitPoints),
	})
}
func (h *Handlers) handleNodes(w http.ResponseWriter, r *http.Request) {
	pd, err := getNodesPageData(&nodesPageDataAdapter{ns: h.engine.NodeService(), bs: h.engine.BinService(), robots: h.engine.GetAllCachedRobots})
	if err != nil {
		log.Printf("nodes page: get page data: %v", err)
	}

	binTypesJSON, _ := json.Marshal(pd.BinTypes)
	edgesJSON, _ := json.Marshal(pd.Edges)

	data := map[string]any{
		"Page":          "nodes",
		"Nodes":         pd.Nodes,
		"Counts":        pd.Counts,
		"TileStates":    pd.TileStates,
		"Zones":         pd.Zones,
		"NodeLabels":    pd.NodeLabels,
		"NodeInfo":      pd.NodeInfo,
		"MapGroups":     pd.MapGroups,
		"MapClassOrder": []string{"ActionPoint", "ChargePoint", "LocationMark"},
		"BinTypes":      pd.BinTypes,
		"Edges":         pd.Edges,
		"ChildCounts":   pd.ChildCounts,
		"Depths":        pd.Depths,
		"WaitingSpots":  pd.WaitingSpots,
		"RobotsAt":      pd.RobotsAt,
		"BinTypesJSON":  string(binTypesJSON),
		"EdgesJSON":     string(edgesJSON),
		// Each part's ratio above 1, for the node modal's inventory (owner,
		// 2026-11-19); {} at a ratio-1 plant or on a failed read.
		"UOPRatiosJSON": uopRatiosJSON(h.payloadRatios()),
	}
	h.render(w, r, "nodes.html", data)
}
func (h *Handlers) handleNodeCreate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	rawName := r.FormValue("name")
	name := strings.TrimSpace(rawName)
	if name != rawName {
		log.Printf("WARNING admin handleNodeCreate: trimmed whitespace from name %q", rawName)
	}

	node := &domain.Node{
		Name:    name,
		Zone:    r.FormValue("zone"),
		Enabled: r.FormValue("enabled") == "on",
	}

	if ntID, err := strconv.ParseInt(r.FormValue("node_type_id"), 10, 64); err == nil && ntID > 0 {
		node.NodeTypeID = &ntID
	}
	if parentID, err := strconv.ParseInt(r.FormValue("parent_id"), 10, 64); err == nil && parentID > 0 {
		node.ParentID = &parentID
	}

	if err := h.engine.NodeService().CreateNode(node); err != nil {
		if service.IsLaneUnmarked(err) {
			http.Error(w, "A lane needs a waiting spot: give this group its waiting spots first.", http.StatusBadRequest)
			return
		}
		if service.IsNodeNameBlank(err) {
			http.Error(w, nodeNeedsAName, http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if err := h.engine.NodeService().ApplyAssignments(node.ID, parseNodeAssignments(r)); err != nil {
		log.Printf("node create: apply assignments for node %d: %v", node.ID, err)
	}

	h.engine.EventBus().Emit(engine.Event{Type: engine.EventNodeUpdated, Payload: engine.NodeUpdatedEvent{
		NodeID: node.ID, NodeName: node.Name, Action: "created",
	}})

	http.Redirect(w, r, "/nodes", http.StatusSeeOther)
}
func (h *Handlers) handleNodeUpdate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	id, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid node id", http.StatusBadRequest)
		return
	}

	node, err := h.engine.NodeService().GetNode(id)
	if err != nil {
		http.Error(w, "node not found", http.StatusNotFound)
		return
	}

	// A SAVE KEEPS WHAT IT WAS NOT SENT (docket B15): the name, the type and
	// the parent, as the zone below. The Nodes page sends all three back every
	// time (hidden inputs), so only a request made by hand leaves one out, and
	// leaving one out used to blank the name, or clear the type and the parent
	// and take a lane slot out of its lane. Sent empty, the type or the parent
	// still clears. enabled is read as before: an unticked box sends nothing.
	// Pinned by TestNodeForms_ARequestWithNoName and
	// TestHandleNodeUpdate_ThePagesOwnSaveKeepsNameTypeAndParent.
	if _, sent := r.Form["name"]; sent {
		rawName := r.FormValue("name")
		name := strings.TrimSpace(rawName)
		if name != rawName {
			log.Printf("WARNING admin handleNodeUpdate: trimmed whitespace from name %q", rawName)
		}
		node.Name = name
	}
	// The nodes page has no zone field: a save that does not send one leaves it.
	if _, sent := r.Form["zone"]; sent {
		node.Zone = r.FormValue("zone")
	}
	node.Enabled = r.FormValue("enabled") == "on"

	if _, sent := r.Form["node_type_id"]; sent {
		if ntID, err := strconv.ParseInt(r.FormValue("node_type_id"), 10, 64); err == nil && ntID > 0 {
			node.NodeTypeID = &ntID
		} else {
			node.NodeTypeID = nil
		}
	}
	if _, sent := r.Form["parent_id"]; sent {
		if parentID, err := strconv.ParseInt(r.FormValue("parent_id"), 10, 64); err == nil && parentID > 0 {
			node.ParentID = &parentID
		} else {
			node.ParentID = nil
		}
	}

	// NodeService.ApplyAssignments always writes the station + bin-type mode,
	// even when the form posts an empty mode — that matches the pre-refactor
	// update-path behavior where an empty mode was written through verbatim.
	a := parseNodeAssignments(r)

	// The holds-bins guard, BEFORE anything is written. Narrowing what a
	// KANBAN may hold can strand the carriers already standing in it;
	// for every other node, and for a widening, this is a no-op.
	//
	// The browser asks the question first (via /kanban/check-types) and
	// carries the answer here as force, because this form POST navigates and a
	// 409 would replace the page with an error document. The guard still runs on
	// this side so a caller that skipped the question is still refused.
	if a.BinTypeMode == "specific" {
		g, gErr := h.engine.NodeService().CheckKanbanTypesChange(
			node.ID, a.BinTypeIDs, r.FormValue("force") == "on")
		if gErr != nil {
			http.Error(w, gErr.Error(), http.StatusInternalServerError)
			return
		}
		if g.Blocked != "" {
			http.Error(w, g.Blocked, http.StatusConflict)
			return
		}
	}

	// THE OLD ASSIGNMENTS FIRST, for the audit rows below.
	beforeAssign := h.nodeAssignmentSnapshot(node.ID)

	sayRename := h.renameWarning(node, r)
	if err := h.engine.NodeService().UpdateNode(node); err != nil {
		// THIS is the path a parentage cycle can actually arrive by. The
		// drag-and-drop reparent endpoint already refuses these shapes for
		// unrelated reasons (its parent must be a lane or group, and a synthetic
		// node cannot be reparented at all), but this form posts parent_id
		// straight through with no such restriction. 400, not 500: the form is
		// well-formed and the operator fixes it by choosing a different parent,
		// and the message already names the chain that makes it impossible.
		// The lane-grain refusal arrives the same way and for the same reason:
		// the form is well-formed and the operator fixes it by switching the
		// LANE rather than one slot inside it. 400, not 500 — and the sentinel's
		// own message already says which.
		code := http.StatusInternalServerError
		if service.IsParentCycle(err) || service.IsSlotEnabledFollowsLane(err) {
			code = http.StatusBadRequest
		}
		if service.IsLaneUnmarked(err) {
			http.Error(w, "A lane needs a waiting spot: give this group its waiting spots first.", http.StatusBadRequest)
			return
		}
		if service.IsNodeNameBlank(err) {
			http.Error(w, nodeNeedsAName, http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), code)
		return
	}
	sayRename()

	if err := h.engine.NodeService().ApplyAssignments(node.ID, a); err != nil {
		log.Printf("node update: apply assignments for node %d: %v", node.ID, err)
	}

	// THE DISPLAY NAME: the only name the page changes. The `name` field above
	// is round-tripped from a HIDDEN input, because the node's name is the
	// fleet's identity. A hand-made request that sends another name is saved,
	// and the next scene sync then deletes a renamed top-level physical node,
	// or keeps a renamed node in a group or lane and adds a second node under
	// the fleet's name (scenesync.SyncFleetNodes). The display name is where a
	// person's label goes, audited like every other write here. Absent field =
	// untouched, so callers that predate the input are exactly as they were.
	if _, sent := r.Form["display_name"]; sent {
		if err := h.engine.NodeService().SetDisplayName(node.ID, r.FormValue("display_name"), h.getUsername(r)); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	// AUDITED — and this is a bigger hole than the one phase 1 set out to close.
	// apiSetNodeBinTypes was named as "the one unaudited write in the modal", but
	// the modal's Allowed Bins and Allowed Stations controls do not go through
	// it: they ride this form POST into ApplyAssignments, which writes four
	// things and audited none of them. Every property write beside them on the
	// same screen has left a trail since the waiting point landed.
	//
	// It stopped being tidiness when press typing started reading node_bin_types:
	// what a position will accept becomes the thing that types an empty pull, so
	// "who narrowed this and when" is a question somebody will ask about an
	// incident.
	h.auditNodeAssignments(node.ID, beforeAssign)

	h.engine.EventBus().Emit(engine.Event{Type: engine.EventNodeUpdated, Payload: engine.NodeUpdatedEvent{
		NodeID: node.ID, NodeName: node.Name, Action: "updated",
	}})

	http.Redirect(w, r, "/nodes", http.StatusSeeOther)
}

// renameWarning reads, before a save writes node, what joins its stored name
// by name, and returns the call that warns and audits it. The caller makes
// that call once the store has taken the save: a save the store refuses (a
// name with nothing in it, a parentage cycle) renamed nothing.
func (h *Handlers) renameWarning(node *domain.Node, r *http.Request) func() {
	previous, err := h.engine.NodeService().GetNode(node.ID)
	if err != nil {
		return func() {}
	}
	said, err := h.engine.NodeService().RenameWarnings(previous, node.Name)
	if err != nil {
		log.Printf("nodes: what joins %s by name: %v", previous.Name, err)
		return func() {}
	}
	if len(said) == 0 {
		return func() {}
	}
	return func() {
		log.Printf("nodes: %s", strings.Join(said, "; "))
		_ = h.engine.AuditService().Append("node", node.ID, "rename_warning", previous.Name, strings.Join(said, "; "), h.kanbanActor(r))
	}
}

func (h *Handlers) handleNodeDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid node id", http.StatusBadRequest)
		return
	}

	node, err := h.engine.NodeService().GetNode(id)
	if err != nil {
		http.Error(w, "node not found", http.StatusNotFound)
		return
	}

	// THE SAME DOOR AS apiDeleteNodeGroup. Only an NGRP name can be an order's
	// source_node, so only an NGRP needs the check — and deleting one here used
	// to strand every order still sourcing from it, where the group door
	// refuses. There is no force option on this form, so the group door's
	// fail-the-orders cascade is not mirrored: that is its explicit choice.
	isGroup := node.NodeTypeCode == protocol.NodeClassNGRP
	// A group a station's claim or a live loader names is kept, as at the group
	// door (NodeService.RefuseNamedGroup, census F-24).
	if err := h.engine.NodeService().RefuseNamedGroup(node); err != nil {
		http.Error(w, err.Error(), groupDeleteRefusalStatus(err))
		return
	}
	if isGroup {
		blocked, bErr := h.engine.OrderService().ListActiveBySourceRef([]string{node.Name})
		if bErr != nil {
			http.Error(w, "failed to check active orders: "+bErr.Error(), http.StatusInternalServerError)
			return
		}
		if len(blocked) > 0 {
			http.Error(w, fmt.Sprintf("cannot delete group: %d active order(s) reference %q as source",
				len(blocked), node.Name), http.StatusConflict)
			return
		}
	}

	// A group goes through the group door's delete, which gives its slots back
	// to the grid and drops its lanes; a bare row delete of a group with
	// children hit the parent key and answered a raw 500 (census F-80). A row
	// Core keeps that names the node (its bin ledger) answers 409, saying why.
	del := h.engine.NodeService().DeleteNode
	if isGroup {
		del = h.engine.NodeService().DeleteNodeGroup
	}
	if err := del(id); err != nil {
		var kept *service.NodeKeptError
		if errors.As(err, &kept) {
			http.Error(w, kept.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), groupDeleteRefusalStatus(err))
		return
	}

	h.engine.EventBus().Emit(engine.Event{Type: engine.EventNodeUpdated, Payload: engine.NodeUpdatedEvent{
		NodeID: id, NodeName: node.Name, Action: "deleted",
	}})

	// And the same notice: the Edge caches the group's structure.
	if isGroup {
		h.orchestration.SendDataToEdge(
			protocol.SubjectNodeStructureChanged,
			protocol.StationBroadcast,
			&protocol.NodeStructureChanged{
				NodeName: node.Name,
				Action:   "group_deleted",
			},
		)
	}

	http.Redirect(w, r, "/nodes", http.StatusSeeOther)
}

// apiNodeOccupancy is POTENTIAL DEAD CODE (2026-06-12). Node occupancy reads
// live bin positions from RDS/SEER (GetNodeOccupancy → GET /binDetails), but RDS
// bin tracking was never set up in production, so this errors on real plants and
// the "Check Occupancy" button has been hidden (see templates/nodes.html). The
// route + handler are kept (not deleted) in case RDS bin tracking ships; remove
// them if it stays unimplemented.
func (h *Handlers) apiNodeOccupancy(w http.ResponseWriter, r *http.Request) {
	results, err := h.engine.GetNodeOccupancy()
	if err != nil {
		code := http.StatusInternalServerError
		if engine.IsFleetUnsupported(err) {
			code = http.StatusNotImplemented
		}
		h.jsonError(w, err.Error(), code)
		return
	}
	h.jsonOK(w, results)
}

// apiNodeDetail returns extended node info (stations, payloads, properties, children).
func (h *Handlers) apiNodeDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil {
		h.jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}

	svc := h.engine.NodeService()

	node, err := svc.GetNode(id)
	if err != nil {
		h.jsonError(w, "not found", http.StatusNotFound)
		return
	}

	stations, err := svc.ListStationsForNode(id)
	if err != nil {
		log.Printf("node detail: list stations for node %d: %v", id, err)
	}
	binTypes, err := svc.ListBinTypesForNode(id)
	if err != nil {
		log.Printf("node detail: list bin types for node %d: %v", id, err)
	}
	props, err := svc.ListNodeProperties(id)
	if err != nil {
		log.Printf("node detail: list properties for node %d: %v", id, err)
	}

	// Effective (inherited) values for child nodes
	effectiveStations, err := svc.GetEffectiveStations(id)
	if err != nil {
		log.Printf("node detail: effective stations for node %d: %v", id, err)
	}
	effectiveBinTypes, err := svc.GetEffectiveBinTypes(id)
	if err != nil {
		log.Printf("node detail: effective bin types for node %d: %v", id, err)
	}

	// Mode properties
	binTypeMode := svc.GetNodeProperty(id, "bin_type_mode")
	stationMode := svc.GetNodeProperty(id, "station_mode")

	var children []*domain.Node
	if node.IsSynthetic {
		children, err = svc.ListChildNodes(id)
		if err != nil {
			log.Printf("node detail: list children for node %d: %v", id, err)
		}
	}

	h.jsonOK(w, map[string]any{
		"node":                node,
		"stations":            stations,
		"bin_types":           binTypes,
		"properties":          props,
		"children":            children,
		"effective_stations":  effectiveStations,
		"effective_bin_types": effectiveBinTypes,
		"bin_type_mode":       binTypeMode,
		"station_mode":        stationMode,
	})
}

// apiNodePropertySet upserts a key-value property on a node.
func (h *Handlers) apiNodePropertySet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID int64  `json:"node_id"`
		Key    string `json:"key"`
		Value  string `json:"value"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.NodeID == 0 || req.Key == "" {
		h.jsonError(w, "node_id and key are required", http.StatusBadRequest)
		return
	}
	// A WAIT POINT MAY NOT BE SHARED BETWEEN GROUPS, and this is one of the two
	// doors where a person is typing one and can be told. The READ path refuses
	// nothing on purpose: a config check on the dispatch hot path strands every
	// robot already standing at that point rather than the person who typed it.
	// The other door is the seeder; the startup census reports what got through.
	if req.Key == dispatch.PropGroupWaitPoints {
		conflicts, err := h.engine.Dispatcher().DuplicateWaitPoints(
			req.NodeID, dispatch.ParseWaitPoints(req.Value))
		if err != nil {
			h.jsonError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if len(conflicts) > 0 {
			// BOTH GROUPS NAMED. "duplicate wait point" tells the person nothing
			// they can act on; the second name is the whole of what they need.
			h.jsonError(w, strings.Join(conflicts, "; ")+" — a wait point is a physical place beside "+
				"ONE block of lanes, and a robot sent to another block's spot is standing in "+
				"somebody's aisle", http.StatusBadRequest)
			return
		}
	}
	// A TABLE TURN THAT CANNOT WORK IS REFUSED HERE, where the person typing it
	// can be told why: a robot held at a node for a turn its fleet cannot make
	// stands there until someone hard-releases it (dispatch/table_turn.go).
	if err := h.engine.Dispatcher().CheckTableTurnProperty(req.NodeID, req.Key, req.Value, false); err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.setNodePropertyAudited(req.NodeID, req.Key, req.Value); err != nil {
		if service.IsLaneUnmarked(err) {
			h.jsonError(w, "This group has lanes, and every lane needs a waiting spot: keep at least one.", http.StatusBadRequest)
			return
		}
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.reloadTableTurnsAfter(req.Key)
	h.jsonSuccess(w)
}

// reloadTableTurnsAfter refreshes the dispatcher's turn nodes after a write to
// one of the turn's properties, so the next plan reads it. A reload that fails
// is logged; the floor reloads on its next pass.
func (h *Handlers) reloadTableTurnsAfter(key string) {
	if !dispatch.IsTableTurnProperty(key) {
		return
	}
	if err := h.engine.Dispatcher().ReloadTableTurns(); err != nil {
		log.Printf("node property %s: reload the table turn nodes: %v", key, err)
	}
}

// apiNodeDisplayNameSet is the Nodes page's display-name write. The node's
// own Name is deliberately unreachable from here: it is the fleet's identity
// (scenesync matches the fleet's location set by name and deletes a physical
// node the scene does not carry), so the editable thing is the display label
// alone - empty clears it, which renders the fleet's name again. The audit
// and the length rule live on the service.
func (h *Handlers) apiNodeDisplayNameSet(w http.ResponseWriter, r *http.Request) {
	nodeID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		h.jsonError(w, "invalid node id", http.StatusBadRequest)
		return
	}
	var req struct {
		DisplayName string `json:"display_name"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	by := h.getUsername(r)
	if by == "" {
		by = protocol.AuditActorUI
	}
	if err := h.engine.NodeService().SetDisplayName(nodeID, req.DisplayName, by); err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.jsonSuccess(w)
}

// setNodePropertyAudited writes one node property and leaves the old→new trail
// behind it.
//
// EXTRACTED SO THERE IS ONE OF IT. A second place that calls SetNodeProperty and
// remembers to append an audit row is how the trail acquires a hole nobody notices
// until they go looking for a change that was never recorded. Anything that writes
// a node property from the UI goes through here.
//
// AUDITED, and this is where the waiting point earns it. Node properties are
// configuration — lane_gate_point decides whether a lane stages robots at all —
// and configuration that changes without a trail is the thing nobody can
// reconstruct afterwards. Same shape as every other admin write (bin_actions).
// Unconditional rather than keyed to the interesting keys: a list of which
// properties deserve an audit row is a list that goes stale.
func (h *Handlers) setNodePropertyAudited(nodeID int64, key, value string) error {
	// THE OLD VALUE FIRST, because an audit row that cannot say what changed
	// records that somebody touched something. Best-effort: a read that fails must
	// not stop the write, it only makes the trail poorer.
	before := h.engine.NodeService().GetNodeProperty(nodeID, key)

	if err := h.engine.NodeService().SetNodeProperty(nodeID, key, value); err != nil {
		return err
	}

	if before != value {
		if err := h.engine.AuditService().Append("node", nodeID, "property:"+key,
			before, value, protocol.AuditActorUI); err != nil {
			log.Printf("node property set: audit %s on node %d: %v", key, nodeID, err)
		}
	}
	return nil
}

// apiSetNodeBinTypes replaces bin type assignments for a node.
func (h *Handlers) apiSetNodeBinTypes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID     int64   `json:"node_id"`
		BinTypeIDs []int64 `json:"bin_type_ids"`
		// Force answers the holds-bins guard below.
		Force bool `json:"force"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.NodeID == 0 {
		h.jsonError(w, "node_id is required", http.StatusBadRequest)
		return
	}
	// THE OLD SET FIRST, for the same reason the property write reads the old
	// value first: an audit row that cannot say what changed records only that
	// somebody touched something. Best-effort — a read that fails must not stop
	// the write, it only makes the trail poorer.
	before := h.nodeBinTypeCodes(req.NodeID)

	// Narrowing what a KANBAN may hold can strand the carriers already
	// standing in it. The guard is a no-op for every other node, and for a
	// widening: it only fires when a resident's type is on its way out.
	g, err := h.engine.NodeService().CheckKanbanTypesChange(req.NodeID, req.BinTypeIDs, req.Force)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !h.kanbanHeld(w, g) {
		return
	}

	if err := h.engine.NodeService().SetNodeBinTypes(req.NodeID, req.BinTypeIDs); err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// AUDITED — this was the one write in the group settings modal that left no
	// trail, while every property write beside it left one. It stopped being a
	// tidiness item when press typing started reading this table: what a position
	// will accept becomes the thing that types an empty pull, so "who narrowed
	// this and when" is a question somebody will ask about an incident.
	//
	// CODES, not ids. The row is read by a person reconstructing a change, and a
	// list of integers requires a second lookup against a table that may have
	// moved on since.
	after := h.nodeBinTypeCodes(req.NodeID)
	if before != after {
		if err := h.engine.AuditService().Append("node", req.NodeID, "bin_types",
			before, after, protocol.AuditActorUI); err != nil {
			log.Printf("set node bin types: audit on node %d: %v", req.NodeID, err)
		}
	}
	h.jsonSuccess(w)
}

// nodeBinTypeCodes renders a node's directly-assigned carrier types as a stable,
// comma-joined code list for the audit trail. Empty string means none assigned,
// which on this table means "no restriction" — a distinction the audit row
// carries by saying nothing, exactly as the resolver reads it.
func (h *Handlers) nodeBinTypeCodes(nodeID int64) string {
	bts, err := h.engine.NodeService().ListBinTypesForNode(nodeID)
	if err != nil {
		log.Printf("set node bin types: read current types on node %d: %v", nodeID, err)
		return ""
	}
	codes := make([]string, 0, len(bts))
	for _, bt := range bts {
		codes = append(codes, bt.Code)
	}
	// ListTypesForNode already orders by code, so the two sides of the audit row
	// are comparable without sorting here.
	return strings.Join(codes, ", ")
}

// nodeAssignmentSnapshot is the four values ApplyAssignments writes, as the
// audit trail renders them.
//
// CODES AND NAMES, not ids: the row is read by a person reconstructing a change,
// and a list of integers needs a second lookup against a table that may have
// moved on since. Best-effort throughout — a read that fails must not stop the
// write, it only makes the trail poorer, which is the same posture the property
// endpoint takes.
type nodeAssignmentSnapshot struct {
	stationMode string
	stations    string
	binTypeMode string
	binTypes    string
}

func (h *Handlers) nodeAssignmentSnapshot(nodeID int64) nodeAssignmentSnapshot {
	svc := h.engine.NodeService()
	snap := nodeAssignmentSnapshot{
		stationMode: svc.GetNodeProperty(nodeID, "station_mode"),
		binTypeMode: svc.GetNodeProperty(nodeID, "bin_type_mode"),
		binTypes:    h.nodeBinTypeCodes(nodeID),
	}
	if sts, err := svc.ListStationsForNode(nodeID); err == nil {
		sorted := append([]string(nil), sts...)
		sort.Strings(sorted)
		snap.stations = strings.Join(sorted, ", ")
	} else {
		log.Printf("node update: read current stations on node %d: %v", nodeID, err)
	}
	return snap
}

// auditNodeAssignments appends one row per assignment that actually moved.
//
// PER FIELD, not one combined row: an operator asking "when did this stop
// accepting the big carrier" is asking about bin_types, and a row that bundles
// four values makes them read three they did not ask about to find out.
func (h *Handlers) auditNodeAssignments(nodeID int64, before nodeAssignmentSnapshot) {
	after := h.nodeAssignmentSnapshot(nodeID)
	rows := []struct{ action, old, new string }{
		{"station_mode", before.stationMode, after.stationMode},
		{"stations", before.stations, after.stations},
		{"bin_type_mode", before.binTypeMode, after.binTypeMode},
		{"bin_types", before.binTypes, after.binTypes},
	}
	for _, row := range rows {
		if row.old == row.new {
			continue
		}
		if err := h.engine.AuditService().Append("node", nodeID, row.action,
			row.old, row.new, protocol.AuditActorUI); err != nil {
			log.Printf("node update: audit %s on node %d: %v", row.action, nodeID, err)
		}
	}
}

// apiGetNodeBinTypes returns bin types assigned to a node.
func (h *Handlers) apiGetNodeBinTypes(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil {
		h.jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	binTypes, err := h.engine.NodeService().ListBinTypesForNode(id)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, binTypes)
}

// apiNodePropertyDelete removes a property from a node.
func (h *Handlers) apiNodePropertyDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID int64  `json:"node_id"`
		Key    string `json:"key"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.NodeID == 0 || req.Key == "" {
		h.jsonError(w, "node_id and key are required", http.StatusBadRequest)
		return
	}
	if err := h.engine.Dispatcher().CheckTableTurnProperty(req.NodeID, req.Key, "", true); err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.engine.NodeService().DeleteNodeProperty(req.NodeID, req.Key); err != nil {
		if service.IsLaneUnmarked(err) {
			h.jsonError(w, "This group has lanes, and every lane needs a waiting spot: keep at least one.", http.StatusBadRequest)
			return
		}
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.reloadTableTurnsAfter(req.Key)
	h.jsonSuccess(w)
}
