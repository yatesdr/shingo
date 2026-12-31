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
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/material"
	"shingocore/service"
)

// nodeNeedsAName is the two form doors' answer to a node with no name:
// the store refuses one (service.IsNodeNameBlank), and a person fixes the
// request by sending one.
const nodeNeedsAName = "A node needs a name: the fleet, the stations and every order know a node by it."

// nodeWriteRefusal is what the two node form doors answer a refused create or
// save with: the store's refusals in a sentence, anything else 500. The form is
// the path a parentage cycle and a lane-grain refusal can arrive by: 400, as the
// form is well-formed and the operator fixes it by choosing another parent or
// switching the lane, and the sentinel's message already says which.
// PIN: TestLaneWriteRefused_TheStoresLaneRefusalsInWords, TestNodeForms_ARequestWithNoName
func nodeWriteRefusal(err error) (string, int) {
	switch {
	case service.IsLaneUnmarked(err):
		return "A lane needs a waiting spot: give this group its waiting spots first.", http.StatusBadRequest
	case service.IsNodeNameBlank(err):
		return nodeNeedsAName, http.StatusBadRequest
	case service.IsParentCycle(err), service.IsSlotEnabledFollowsLane(err):
		return err.Error(), http.StatusBadRequest
	}
	if says, status := laneWriteRefused(err); says != "" {
		return says, status
	}
	return err.Error(), http.StatusInternalServerError
}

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
		// One word per group card, rendered as data-map-mark.
		"GroupMapMarks": pd.MapMarks,
		"RobotsAt":      pd.RobotsAt,
		"BinTypesJSON":  string(binTypesJSON),
		"EdgesJSON":     string(edgesJSON),
		// Each part's ratio above 1, for the node modal's inventory;
		// {} at a ratio-1 plant or on a failed read.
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
		says, status := nodeWriteRefusal(err)
		http.Error(w, says, status)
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

	// A save keeps what it was not sent: the name, the type and the parent, as
	// the zone below. The page sends all three every time (hidden inputs);
	// sent empty, the type or the parent still clears. enabled is read as an
	// unticked box sends it: nothing.
	// PIN: TestNodeForms_ARequestWithNoName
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

	// NodeService.ApplyAssignments writes the bin-type mode as posted, an empty
	// one too, and the station mode likewise except on a slot directly under a
	// group, which keeps no stations of its own (NodeService.isSlotOfGroup).
	a := parseNodeAssignments(r)

	// The holds-bins guard, before anything is written: narrowing what a kanban
	// may hold can strand carriers standing in it. The browser asks first
	// (/kanban/check-types) and carries the answer as force, because this form
	// POST navigates; the guard still runs so a caller that skipped it is refused.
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
		says, status := nodeWriteRefusal(err)
		http.Error(w, says, status)
		return
	}
	sayRename()

	if err := h.engine.NodeService().ApplyAssignments(node.ID, a); err != nil {
		log.Printf("node update: apply assignments for node %d: %v", node.ID, err)
	}

	// The display name is the only name the page changes; `name` round-trips
	// from a hidden input because it is the fleet's identity, and a renamed
	// node is undone or doubled by the next scene sync (scenesync.SyncFleetNodes).
	// Audited like every write here; an absent field leaves it untouched.
	if _, sent := r.Form["display_name"]; sent {
		if err := h.engine.NodeService().SetDisplayName(node.ID, r.FormValue("display_name"), h.getUsername(r)); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	// Audited: the modal's Allowed Bins and Allowed Stations ride this form
	// into ApplyAssignments, and what a position accepts types an empty pull,
	// so "who narrowed this and when" is a question someone will ask.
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
	// door (NodeService.RefuseNamedGroup).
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
			// The group pop-up's words for the orders (ordersWaiting); with
			// no force here, what to do instead of "fails them".
			waiting, them := ordersWaiting(len(blocked), node.Name)
			http.Error(w, fmt.Sprintf("%s: let %s finish or cancel %s, then delete the group.", waiting, them, them),
				http.StatusConflict)
			return
		}
	}

	// A lane that holds slots is kept and says so: the slots' parent key refuses
	// the bare row delete, and moving the slots out is the person's to choose.
	// PIN: TestHandleNodeDelete_ALaneThatHoldsSlotsIsKept
	if node.NodeTypeCode == protocol.NodeClassLANE {
		slots, err := h.engine.NodeService().ListLaneSlots(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if len(slots) > 0 {
			http.Error(w, fmt.Sprintf("%s holds %d slot(s): move them out of the lane, then delete it.",
				node.Name, len(slots)), http.StatusConflict)
			return
		}
	}

	// A lane the delete removes, the node or one in the group, that a kanban
	// names as a source is kept, naming the kanbans: this form has no confirm
	// to carry force back, as for orders above.
	// PIN: TestGroupDeleteDoors_ALaneAKanbanNamesAsASource
	held, err := h.engine.NodeService().CheckNodeDeleteChange(id, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if held.Blocked != "" {
		http.Error(w, held.Blocked, http.StatusConflict)
		return
	}

	// A group goes through the group door's delete, which gives its slots back
	// to the grid and drops its lanes; a bare row delete of a group with
	// children hits the parent key and answers a raw 500. A row
	// Core keeps that names the node (its bin ledger) answers 409, saying why.
	del := h.engine.NodeService().DeleteNode
	if isGroup {
		del = h.engine.NodeService().DeleteNodeGroup
	}
	if err := del(id); err != nil {
		if kept, ok := errors.AsType[*service.NodeKeptError](err); ok {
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

// apiNodeOccupancy reads live bin positions from the fleet (GetNodeOccupancy,
// RDS GET /binDetails). RDS bin tracking is not set up in production, so this
// errors on real plants and the nodes page hides its "Check Occupancy" button;
// the route stays for when bin tracking ships.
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

// propertySetKeys are the keys the property door writes: a node's own settings,
// each read where it is named: the table turn's side and radius
// (dispatch/table_turn.go; nodes-detail.js posts them) and the CMS storeroom
// (docs/cms-integration.md).
var propertySetKeys = map[string]bool{
	dispatch.PropTableTurnSide:    true,
	dispatch.PropTableTurnRad:     true,
	material.CMSStoreroomProperty: true,
}

// groupSettingDoors is the door that saves each group key the property door
// refuses: the waiting spots with the layout they are checked against, the
// rest with the group's settings; a node's two modes on its form too.
var groupSettingDoors = map[string]string{
	dispatch.PropGroupWaitPoints:      "POST /api/nodegroup/layout",
	binresolver.PropRetrieveAlgorithm: "POST /api/nodegroup/settings",
	binresolver.PropStoreAlgorithm:    "POST /api/nodegroup/settings",
	binresolver.PropResolveAround:     "POST /api/nodegroup/settings",
	"station_mode":                    "POST /api/nodegroup/settings or the node form",
	"bin_type_mode":                   "POST /api/nodegroup/settings or the node form",
}

// propertySetRefused is why the property door will not write key, or "": a
// group key names the door that saves it, and a key not in propertySetKeys is
// one Core does not read.
func propertySetRefused(key string) string {
	if door := groupSettingDoors[key]; door != "" {
		return fmt.Sprintf("%q is saved by %s.", key, door)
	}
	if !propertySetKeys[key] {
		return fmt.Sprintf("%q is not a node setting Core reads.", key)
	}
	return ""
}

// apiNodePropertySet upserts one of a node's own settings (propertySetKeys).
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
	// A node's own keys only, before anything is written; a group's are
	// refused naming the door that saves them (propertySetRefused).
	// PIN: TestApiNodePropertySet_AKeyOrValueNothingReadsIsRefused
	if why := propertySetRefused(req.Key); why != "" {
		h.jsonError(w, why, http.StatusBadRequest)
		return
	}
	// A TABLE TURN THAT CANNOT WORK IS REFUSED HERE, where the person typing it
	// can be told why: a robot held at a node for a turn its fleet cannot make
	// stands there until someone cancels it or clears the node's angle
	// (dispatch/table_turn_hold.go).
	if err := h.engine.Dispatcher().CheckTableTurnProperty(req.NodeID, req.Key, req.Value, false); err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.setNodePropertyAudited(req.NodeID, req.Key, req.Value); err != nil {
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
// behind it. The property door and the group settings save write through here;
// the layout save writes the waiting spots in its own transaction, and the node
// form's two modes go through ApplyAssignments with their own audit rows. Node
// properties are configuration (a table turn's side is which way a robot turns
// at the node). Unconditional, not keyed to the interesting keys: such a list goes stale.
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

	// Audited, in codes, not ids: what a position accepts types an empty pull,
	// so "who narrowed this and when" is a question someone will ask, and a
	// list of integers needs a second lookup against a table that may have
	// moved on.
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
