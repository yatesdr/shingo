package www

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"shingo/protocol"
	"shingocore/engine"
	"shingocore/service"
)

// Kanban-group endpoints: the Kanban tab of a node group's pop-up on the
// Nodes page. A kanban is an NGRP whose loop of EMPTY carriers Core holds
// near the equipment that consumes them; the level keeper
// (engine/kanban_keeper.go) holds the levels written here (its layer rows:
// docs/terminology.md, "Tops & Bottoms"). Nothing sources on them.
//
// apiKanbanSave takes every part in one save, an absent key leaving its part as
// stored. It is the one kanban write: NodeService.SaveKanban, the session's user
// its audit actor.

// kanbanActor names the audit rows of this request: the session's user, or the
// generic UI actor when there is none.
func (h *Handlers) kanbanActor(r *http.Request) string {
	if u := h.getUsername(r); u != "" {
		return u
	}
	return protocol.AuditActorUI
}

// apiKanban returns one group's whole kanban configuration.
//
// GET /api/nodes/kanban?id=<group node id>
func (h *Handlers) apiKanban(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil || id == 0 {
		h.jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	cfg, err := h.engine.NodeService().GetKanban(id)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, cfg)
}

// apiKanbanFamilies is the card's family table: pool, minimum and room from the save's own
// arithmetic, and the keeper's last tick for where the carts are. The page joins them. One
// statement per read here, on a page and never on a tick.
//
// GET /api/nodes/kanban/families?group_node_id=<group node id>
func (h *Handlers) apiKanbanFamilies(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.URL.Query().Get("group_node_id"), 10, 64)
	if err != nil || id == 0 {
		h.jsonError(w, "invalid group_node_id", http.StatusBadRequest)
		return
	}
	svc := h.engine.NodeService()
	node, err := svc.GetNode(id)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusNotFound)
		return
	}
	rows, err := svc.ListKanbanFamilies(id)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	found := []engine.KanbanFamilyState{}
	for _, f := range h.engine.KanbanFamilyStates() {
		if f.GroupNode == node.Name {
			found = append(found, f)
		}
	}
	h.jsonOK(w, map[string]any{"families": rows, "found": found})
}

// kanbanPool is one family's pool on a save: what the loop owns of the family.
type kanbanPool struct {
	FamilyID int64 `json:"family_id"`
	Pool     int   `json:"pool"`
}

// kanbanPools reads a save's pools, by family: each names its family and none is
// negative, or the request is at fault (400).
func kanbanPools(in []kanbanPool) (map[int64]int, error) {
	pools := make(map[int64]int, len(in))
	for _, p := range in {
		if p.Pool < 0 || p.FamilyID == 0 {
			return nil, errors.New("a pool names its family and cannot be negative")
		}
		pools[p.FamilyID] = p.Pool
	}
	return pools, nil
}

// apiKanbanProcessOptions returns the picker's contents: each process
// with the Core nodes its claims resolve to.
//
// GET /api/nodes/process-options
func (h *Handlers) apiKanbanProcessOptions(w http.ResponseWriter, r *http.Request) {
	opts, err := h.engine.NodeService().ListProcessNodeOptions()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, map[string]any{"processes": opts})
}

// apiKanbanCheckTypes runs the holds-bins guard for a pending Allowed Bins
// change WITHOUT writing anything: POST /api/nodes/kanban/check-types. That
// control rides the node form's ordinary POST, which navigates, so a 409 there
// would replace the page with an error document; the browser asks here first
// and carries the answer into the form as force. The form handler runs the
// same guard, so a caller that skips the question is still refused.
func (h *Handlers) apiKanbanCheckTypes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID     int64   `json:"node_id"`
		BinTypeIDs []int64 `json:"bin_type_ids"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.NodeID == 0 {
		h.jsonError(w, "node_id is required", http.StatusBadRequest)
		return
	}
	g, err := h.engine.NodeService().CheckKanbanTypesChange(req.NodeID, req.BinTypeIDs, false)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, map[string]any{"blocked": g.Blocked})
}

// kanbanLayerWant is one wanted height on a level's save: how many carts of
// the level's type, standing this many layers high, the group wants.
type kanbanLayerWant struct {
	Layers int `json:"layers"`
	Want   int `json:"want"`
}

// layerWantRows reads a level save's wanted heights: each 0 layers (the tops &
// bottoms row) or more, wanted zero or more times, no height twice. A
// malformed list is the request's fault (400), the same as a missing id; what
// the group can hold, and whether the type can be wanted at a height at all,
// are the save's rules (the service's setKanbanLevel).
func layerWantRows(in []kanbanLayerWant) ([]service.KanbanLayerWant, error) {
	out := make([]service.KanbanLayerWant, 0, len(in))
	seen := map[int]bool{}
	for _, lw := range in {
		if lw.Layers < 0 {
			return nil, fmt.Errorf("a wanted height is 0 layers (tops & bottoms) or more (got %d)", lw.Layers)
		}
		if lw.Want < 0 {
			return nil, fmt.Errorf("the want at %d layers cannot be negative (got %d)", lw.Layers, lw.Want)
		}
		if seen[lw.Layers] {
			return nil, fmt.Errorf("%d layers is listed twice", lw.Layers)
		}
		seen[lw.Layers] = true
		out = append(out, service.KanbanLayerWant{Layers: lw.Layers, Want: lw.Want})
	}
	return out, nil
}

// kanbanSaveRequest is the card's one save (apiKanbanSave). An absent key leaves its part
// as stored, and a list, empty included, replaces it. was_supports is the supports the card
// loaded: required, so no save is made over a read it never had.
type kanbanSaveRequest struct {
	GroupNodeID        int64             `json:"group_node_id"`
	WasSupports        *[]int64          `json:"was_supports"`
	StrictSourcing     *bool             `json:"strict_sourcing"`
	MaintenanceStation *string           `json:"maintenance_station"`
	Levels             []kanbanLevelLine `json:"levels"`
	RemoveLevels       []int64           `json:"remove_levels"`
	ProcessNodeIDs     *[]int64          `json:"process_node_ids"`
	SourceNodeIDs      *[]int64          `json:"source_node_ids"`
	Pools              []kanbanPool      `json:"pools"`
	// Force answers the holds-bins guard; the rules have none.
	Force bool `json:"force"`
}

// kanbanLevelLine is one level line of the card's save: an absent want or layer_wants
// leaves the stored one (service.KanbanLevelSave).
type kanbanLevelLine struct {
	BinTypeID  int64              `json:"bin_type_id"`
	Want       *int               `json:"want"`
	LayerWants *[]kanbanLayerWant `json:"layer_wants"`
}

// save is the request as the service's one save, or the request's fault (400).
func (req kanbanSaveRequest) save(actor string) (service.KanbanSave, error) {
	save := service.KanbanSave{GroupNodeID: req.GroupNodeID, Actor: actor, WasSupports: req.WasSupports,
		Strict: req.StrictSourcing, Station: req.MaintenanceStation, RemoveLevels: req.RemoveLevels,
		Supports: req.ProcessNodeIDs, Sources: req.SourceNodeIDs}
	for _, lv := range req.Levels {
		if lv.BinTypeID == 0 {
			return save, errors.New("a level names its bin_type_id")
		}
		line := service.KanbanLevelSave{BinTypeID: lv.BinTypeID, Want: lv.Want}
		if lv.LayerWants != nil {
			wants, err := layerWantRows(*lv.LayerWants)
			if err != nil {
				return save, err
			}
			line.LayerWants = &wants
		}
		save.Levels = append(save.Levels, line)
	}
	if req.Pools != nil {
		pools, err := kanbanPools(req.Pools)
		if err != nil {
			return save, err
		}
		save.Pools = pools
	}
	return save, nil
}

// apiKanbanSave is the card's one save: every part it carries, all of it or none of it.
//
// POST /api/nodes/kanban/save
//
// Each refusal writes nothing: 400 for a malformed request; 409 {error: "Changed since you
// opened it."} when was_supports is not what is stored; 409 {error} for a rule; 409
// {needs_force, error, drain} for the holds-bins question, re-sent with force. The answer
// is {ok: true, warnings?, drain?}.
// PIN: TestKanban_TheOneSaveDoor
func (h *Handlers) apiKanbanSave(w http.ResponseWriter, r *http.Request) {
	var req kanbanSaveRequest
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.GroupNodeID == 0 || req.WasSupports == nil {
		h.jsonError(w, "group_node_id and was_supports are required", http.StatusBadRequest)
		return
	}
	save, err := req.save(h.kanbanActor(r))
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	// The rules first, so a stale read or a refusal is named ahead of the guard's question.
	chk, err := h.engine.NodeService().CheckKanbanSave(save)
	if !h.kanbanSaved(w, err) || !h.kanbanRefused(w, chk) {
		return
	}
	g, err := h.kanbanSaveGuard(save, req.Force)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !h.kanbanHeld(w, g) {
		return
	}
	chk, err = h.engine.NodeService().SaveKanban(save)
	if !h.kanbanSaved(w, err) || !h.kanbanRefused(w, chk) {
		return
	}
	answer := map[string]any{"ok": true}
	if len(chk.Warnings) > 0 {
		answer["warnings"] = chk.Warnings
	}
	if len(g.Drain) > 0 {
		answer["drain"] = g.Drain
	}
	h.jsonOK(w, answer)
}

// kanbanSaveGuard asks the holds-bins guards a save's parts trip, as one question: turning
// the reserve on (CheckKanbanSettingsChange) and narrowing the supports
// (CheckKanbanSupportsChange).
func (h *Handlers) kanbanSaveGuard(save service.KanbanSave, force bool) (service.KanbanGuard, error) {
	var g service.KanbanGuard
	if save.Strict != nil {
		var err error
		g, err = h.engine.NodeService().CheckKanbanSettingsChange(save.GroupNodeID,
			service.KanbanSettings{StrictSourcing: *save.Strict}, force)
		if err != nil {
			return g, err
		}
	}
	if save.Supports != nil {
		sg, err := h.engine.NodeService().CheckKanbanSupportsChange(save.GroupNodeID, *save.Supports, force)
		if err != nil {
			return g, err
		}
		if sg.Blocked != "" {
			g.Blocked = strings.TrimPrefix(g.Blocked+"; "+sg.Blocked, "; ")
		}
	}
	return g, nil
}

// kanbanSaved writes a failed save's answer and reports whether the caller should
// CONTINUE: a stale save is a 409 the card shows as it is, anything else a 500.
func (h *Handlers) kanbanSaved(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, service.ErrKanbanChanged):
		h.jsonError(w, "Changed since you opened it.", http.StatusConflict)
	default:
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
	}
	return false
}

// kanbanRefused writes the refusal response and reports whether the
// caller should CONTINUE (true = nothing was refused).
//
// 409 rather than 400: the request is well-formed, and what stops it is the
// state of the plant's configuration around it — a distinction worth keeping,
// because a client cannot fix a 400 by changing anything but the request.
func (h *Handlers) kanbanRefused(w http.ResponseWriter, chk service.KanbanCheck) bool {
	if err := chk.Err(); err != nil {
		h.jsonError(w, err.Error(), http.StatusConflict)
		return false
	}
	return true
}

// kanbanHeld writes the holds-bins response and reports whether the
// caller should CONTINUE (true = nothing is standing in the way).
//
// 409 with needs_force, which the browser turns into a confirm dialog and
// re-sends with force. The distinction from a plain refusal matters to the
// client and to nobody else: a rule refusal is final, this one has an answer.
// drain and kanbans are written when the guard names any.
func (h *Handlers) kanbanHeld(w http.ResponseWriter, g service.KanbanGuard) bool {
	if g.Blocked == "" {
		return true
	}
	ans := map[string]any{"error": g.Blocked, "needs_force": true}
	if len(g.Drain) > 0 {
		ans["drain"] = g.Drain
	}
	if len(g.Kanbans) > 0 {
		ans["kanbans"] = g.Kanbans
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(ans)
	return false
}
