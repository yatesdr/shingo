package www

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/engine"
	"shingocore/service"
)

func (h *Handlers) apiCreateNodeGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}

	// A name with nothing in it, spaces included, is the store's refusal
	// (nodes.NameIsBlank), answered here.
	id, err := h.engine.NodeService().CreateNodeGroup(req.Name)
	if service.IsNodeNameBlank(err) {
		h.jsonError(w, "name is required", http.StatusBadRequest)
		return
	}
	if err != nil {
		h.jsonError(w, "create node group: "+err.Error(), http.StatusInternalServerError)
		return
	}

	h.engine.EventBus().Emit(engine.Event{Type: engine.EventNodeUpdated, Payload: engine.NodeUpdatedEvent{
		NodeID: id, NodeName: req.Name, Action: "created",
	}})

	h.jsonOK(w, map[string]any{"id": id, "name": req.Name})
}

// laneWriteRefused is the sentence and status for a node write the store
// refused because two slots of a lane would stand at one depth (409, in the
// database's words, which name the lane and slots), or "", 0 for any other
// error.
// PIN: TestLaneWriteRefused_TheStoresLaneRefusalsInWords
func laneWriteRefused(err error) (string, int) {
	detail, ok := service.LaneDepthTaken(err)
	if !ok {
		return "", 0
	}
	if detail == "" {
		return "Two slots of the lane would stand at one depth.", http.StatusConflict
	}
	return asSentence(detail), http.StatusConflict
}

// asSentence is a store refusal's words as a sentence for the page: the first
// letter raised and one full stop.
func asSentence(words string) string {
	words = strings.TrimSuffix(strings.TrimSpace(words), ".")
	if words == "" {
		return ""
	}
	return strings.ToUpper(words[:1]) + words[1:] + "."
}

// apiGetGroupLayout is the group pop-up's one read (service.GroupSetup): its
// settings, its layout front to back, its waiting spots, what the synced map
// reads of it, and the kanban's state.
// PIN: TestApiGetGroupLayout_TheGroupAsThePopUpDrawsIt
func (h *Handlers) apiGetGroupLayout(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil {
		h.jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	ns := h.engine.NodeService()
	g, err := ns.GetNode(id)
	if err != nil || g == nil {
		h.jsonError(w, "group not found", http.StatusNotFound)
		return
	}
	if g.NodeTypeCode != protocol.NodeClassNGRP {
		h.jsonError(w, g.Name+" is not a node group", http.StatusBadRequest)
		return
	}
	setup, err := ns.GroupSetup(id)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	setup.Group.RetrieveAlgorithm = ns.GetNodeProperty(id, binresolver.PropRetrieveAlgorithm)
	setup.Group.StoreAlgorithm = ns.GetNodeProperty(id, binresolver.PropStoreAlgorithm)
	setup.Group.ResolveAround = ns.GetNodeProperty(id, binresolver.PropResolveAround)
	h.jsonOK(w, setup)
}

// groupLayoutReq is POST /api/nodegroup/layout: the group's whole layout
// after the save, was, the version GET /api/nodegroup/layout answered, and
// force, the confirm of a removal the kanban guard held.
type groupLayoutReq struct {
	GroupID int64   `json:"group_id"`
	Was     string  `json:"was"`
	Force   bool    `json:"force"`
	Direct  []int64 `json:"direct"`
	Lanes   []struct {
		ID    int64   `json:"id"`
		Name  string  `json:"name"`
		Slots []int64 `json:"slots"`
	} `json:"lanes"`
	WaitPoints []string `json:"wait_points"`
	BinTypeID  *int64   `json:"bin_type_id"`
}

// apiWriteGroupLayout is the group pop-up's layout save (engine
// WriteGroupLayout): {ok, version, lanes_made, issued?}, lanes_made the new
// lanes' ids in the order the body lists them, issued the line naming an
// order bound to what it moved that its check did not see
// (LayoutSaved.IssuedWhileSaving), for the page to show. A refusal writes
// nothing and is {error, changed?, order_ids?}: 400 for a body that cannot be
// written, 409 for one the plant's state refuses; changed marks a layout that
// changed since the page read it. A lane it removes that a kanban names as a source
// is 409 {error, needs_force, kanbans} (kanbanHeld): the same body with force
// writes, and the source goes with the lane.
// PIN: TestApiWriteGroupLayout_TheSaveAndItsRefusals
func (h *Handlers) apiWriteGroupLayout(w http.ResponseWriter, r *http.Request) {
	var req groupLayoutReq
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.GroupID == 0 {
		h.jsonError(w, "group_id is required", http.StatusBadRequest)
		return
	}
	write := service.GroupLayoutWrite{GroupID: req.GroupID, Was: req.Was, Direct: req.Direct,
		WaitPoints: req.WaitPoints, BinTypeID: req.BinTypeID}
	for _, l := range req.Lanes {
		write.Lanes = append(write.Lanes, service.LayoutLane{ID: l.ID, Name: l.Name, Slots: l.Slots})
	}
	saved, err := h.orchestration.WriteGroupLayout(write, req.Force)
	var refused *service.LayoutRefusal
	switch {
	case errors.As(err, &refused) && refused.Held != nil:
		h.kanbanHeld(w, *refused.Held)
	case errors.As(err, &refused):
		status := http.StatusConflict
		if refused.Invalid {
			status = http.StatusBadRequest
		}
		ans := map[string]any{"error": asSentence(refused.Says)}
		if refused.Changed {
			ans["changed"] = true
		}
		if len(refused.OrderIDs) > 0 {
			ans["order_ids"] = refused.OrderIDs
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(ans)
	case err != nil:
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
	default:
		made := append([]int64{}, saved.LanesMade...)
		ans := map[string]any{"ok": true, "version": saved.Version, "lanes_made": made}
		if line := saved.IssuedWhileSaving(); line != "" {
			ans["issued"] = line
		}
		h.jsonOK(w, ans)
	}
}

func (h *Handlers) apiDeleteNodeGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    int64 `json:"id"`
		Force bool  `json:"force"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}

	// Look up the group so we can check its type and name
	group, err := h.engine.NodeService().GetNode(req.ID)
	if err != nil {
		h.jsonError(w, "group not found", http.StatusNotFound)
		return
	}

	// A group a station's claim or a live loader names is kept, force or not:
	// force fails orders, it cannot re-point a claim or a loader. Asked before
	// the orders, so a delete it refuses has failed nothing.
	if err := h.engine.NodeService().RefuseNamedGroup(group); err != nil {
		h.groupDeleteRefused(w, err)
		return
	}

	// Without force the delete asks once, before it writes or fails anything,
	// naming everything a forced delete does: the kanban sources the lanes it
	// removes drop (CheckNodeDeleteChange) and the orders waiting to take from
	// the group that it fails. Force answers both.
	// PIN: TestApiDeleteNodeGroup_OneConfirmNamesWhatForceDoes
	held, err := h.engine.NodeService().CheckNodeDeleteChange(group.ID, req.Force)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Only a group's name stands as an order's source: a lane or another node
	// has no orders to ask about.
	var refs []string
	if group.NodeTypeCode == protocol.NodeClassNGRP {
		refs = []string{group.Name}
	}
	blocked, err := h.engine.OrderService().ListActiveBySourceRef(refs)
	if err != nil {
		h.jsonError(w, "failed to check active orders: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if !req.Force && (held.Blocked != "" || len(blocked) > 0) {
		orderIDs := make([]int64, len(blocked))
		for i, o := range blocked {
			orderIDs[i] = o.ID
		}
		h.deleteAsked(w, group.Name, held, orderIDs)
		return
	}
	for _, order := range blocked {
		ended, _ := h.engine.OrderService().FailAtomic(order.ID,
			fmt.Sprintf("source group %q deleted", group.Name))
		if !ended {
			// Another ending got there first: it told the station.
			continue
		}
		// Populate EdgeUUID/StationID so the EventOrderFailed handler's
		// notification gate routes the message to Edge.
		h.engine.EventBus().Emit(engine.Event{
			Type: engine.EventOrderFailed,
			Payload: engine.OrderFailedEvent{
				OrderID:         order.ID,
				EdgeUUID:        order.EdgeUUID,
				StationID:       order.Requester(),
				ErrorCode:       "group_deleted",
				Detail:          "source group deleted",
				RecoversOrderID: order.RecoversOrderID,
			},
		})
	}

	if err := h.engine.NodeService().DeleteNodeGroup(req.ID); err != nil {
		h.groupDeleteRefused(w, err)
		return
	}

	h.engine.EventBus().Emit(engine.Event{Type: engine.EventNodeUpdated, Payload: engine.NodeUpdatedEvent{
		NodeID: req.ID, Action: "deleted",
	}})

	// Notify Edge of group deletion
	if group.NodeTypeCode == protocol.NodeClassNGRP {
		h.orchestration.SendDataToEdge(
			protocol.SubjectNodeStructureChanged,
			protocol.StationBroadcast,
			&protocol.NodeStructureChanged{
				NodeName: group.Name,
				Action:   "group_deleted",
			},
		)
	}

	h.jsonSuccess(w)
}

// groupDeleteRefused answers a group delete that err stopped: 409 with who
// names the group (named_by) for service.ErrGroupNamed, 500 otherwise.
func (h *Handlers) groupDeleteRefused(w http.ResponseWriter, err error) {
	var named *service.GroupNamedError
	var kept *service.NodeKeptError
	switch {
	case errors.As(err, &named):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{"error": named.Error(), "named_by": named.NamedBy})
	case errors.As(err, &kept):
		h.jsonError(w, kept.Error(), http.StatusConflict)
	default:
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
	}
}

// deleteAsked answers a group delete that only force would carry out: one 409
// with needs_force whose one line names the kanban sources the delete drops
// (the guard's sentence) and the waiting orders it fails; kanbans and order_ids
// are written only when they name any.
// PIN: TestApiDeleteNodeGroup_OneConfirmNamesWhatForceDoes
func (h *Handlers) deleteAsked(w http.ResponseWriter, group string, held service.KanbanGuard, orderIDs []int64) {
	ans := map[string]any{"needs_force": true}
	var says []string
	if held.Blocked != "" {
		says = append(says, held.Blocked)
	}
	if len(held.Kanbans) > 0 {
		ans["kanbans"] = held.Kanbans
	}
	if len(orderIDs) > 0 {
		waiting, them := ordersWaiting(len(orderIDs), group)
		says = append(says, waiting+": deleting the group fails "+them+".")
		ans["order_ids"] = orderIDs
	}
	ans["error"] = strings.Join(says, " ")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(ans)
}

// ordersWaiting is the group deletes' words for the orders waiting to take
// from a group (OrderService.ListActiveBySourceRef), "1 order waiting to take
// from G" or "N orders ...", and the word that stands for them after.
// PIN: TestApiDeleteNodeGroup_OneConfirmNamesWhatForceDoes
// PIN: TestHandleNodeDelete_NGRPWithActiveOrdersIsRefused
func ordersWaiting(n int, group string) (says, them string) {
	if n == 1 {
		return "1 order waiting to take from " + group, "it"
	}
	return fmt.Sprintf("%d orders waiting to take from %s", n, group), "them"
}

// groupDeleteRefusalStatus is the status a node delete that err stopped
// answers: 409 for a group a claim or a loader names (service.ErrGroupNamed),
// a node a kept row names (service.ErrNodeKept) and a lane a kanban names as
// a source (service.ErrLaneSourced); 500 otherwise.
func groupDeleteRefusalStatus(err error) int {
	if errors.Is(err, service.ErrGroupNamed) || errors.Is(err, service.ErrNodeKept) ||
		errors.Is(err, service.ErrLaneSourced) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}
