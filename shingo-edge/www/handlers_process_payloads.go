// handlers_process_payloads.go — the process PART SET endpoint, and the
// routing set's list-shaped write beside it.
//
// Two lists, two bodies, two refusals: Add Process writes what a cell may
// route and run as one list each, one transaction, not one POST per name.
// Neither broadcasts anything of its own: like every /api write, a 2xx is
// followed by the boards' one coalesced nudge (nudgeAfterWrite).

package www

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"shingoedge/domain"
	"shingoedge/service"
)

// apiListProcessPayloads is the STORED half of the part set — what the sheet
// that edits it opens on.
//
// THE STORED HALF AND NOT THE PALETTE, which is the union with what the
// process's live claims already run (store/processes.ProcessPalette). A sheet
// opened on the union would let an engineer untick a part they cannot remove:
// the claim keeps it offered, so Save would look like it had done nothing. The
// composer reads the palette; this one is for the editor.
func (h *Handlers) apiListProcessPayloads(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	codes, err := h.engine.ProcessService().ListProcessPayloads(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if codes == nil {
		codes = []string{}
	}
	writeJSON(w, codes)
}

// apiSetProcessPayloads replaces a process's part set with the list in the
// body. A SET-TO, because the picker holds the whole list and an engineer who
// unticks a part means it should stop being offered.
//
// AN EMPTY LIST IS AN ANSWER, not a body to refuse: "this cell has no part set
// of its own" is a real state, and the palette is still the union with what
// its claims run, so an empty set never empties a working picker.
func (h *Handlers) apiSetProcessPayloads(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	var req struct {
		Payloads []string `json:"payloads"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.engine.ProcessService().ReplaceProcessPayloads(id, req.Payloads); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.requestBackup("process-payloads-updated")
	writeJSON(w, map[string]string{"status": "ok"})
}

// apiPutRoutingNodes is the routing set's one write: {"nodes": [...]} added or
// adopted and {"remove": [...]} taken out (name and role), in one transaction.
//
// It is validated whole, then written whole: a bad role or a name Core does
// not have refuses the body before any of it lands, and a row the store
// refuses halfway rolls the rest back, as SetNodes does for a station's node
// list. It takes out only what it names (store.DB.PutRoutingNodes says why
// a set-to is the wrong shape), and the answer carries each removal's warning.
func (h *Handlers) apiPutRoutingNodes(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	type routingRow struct {
		CoreNodeName string `json:"core_node_name"`
		Role         string `json:"role"`
	}
	var req struct {
		Nodes  []routingRow `json:"nodes"`
		Remove []routingRow `json:"remove"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rows := make([]domain.RoutingNodeInput, 0, len(req.Nodes))
	kinds := h.coreNodeKinds()
	for _, n := range req.Nodes {
		name := strings.TrimSpace(n.CoreNodeName)
		if name == "" {
			writeError(w, http.StatusBadRequest, "a routing row needs a node name")
			return
		}
		if !domain.IsRoutingRole(n.Role) {
			writeError(w, http.StatusBadRequest,
				name+": role must be source, staging or destination, not "+n.Role)
			return
		}
		// The same guard as a process_node write and as the single-row POST: a
		// name Core does not have is refused when Core's list is there to check,
		// and allowed (and logged) when it is not.
		if msg, unknown := h.coreNodeNameIsUnknown(name); unknown {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
		// Refused here as well as by the store: the store's refusal rolls the
		// list back but answers 500; here it is a 400 with the sentence.
		if msg := kinds.LegRefusal(n.Role, name); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
		rows = append(rows, domain.RoutingNodeInput{CoreNodeName: name, Role: n.Role})
	}
	remove := make([]domain.RoutingNodeInput, 0, len(req.Remove))
	for _, n := range req.Remove {
		if !domain.IsRoutingRole(n.Role) {
			writeError(w, http.StatusBadRequest,
				n.CoreNodeName+": role must be source, staging or destination, not "+n.Role)
			return
		}
		remove = append(remove, domain.RoutingNodeInput{CoreNodeName: strings.TrimSpace(n.CoreNodeName), Role: n.Role})
	}
	user, _ := h.sessions.getUser(r)
	removals, err := h.engine.ProcessService().PutRoutingNodes(kinds, id, rows, remove, user)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrRoutingNodeIsPosition):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, service.ErrInvalidRoutingRole):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	h.requestBackup("routing-node-updated")
	// What each removal orphans, as the single-row DELETE answers it: the
	// desktop shows the warnings, and a removal never refuses.
	warnings := []string{}
	for _, rm := range removals {
		if rm.Warning != "" {
			warnings = append(warnings, rm.Warning)
		}
	}
	writeJSON(w, map[string]any{"status": "ok", "warnings": warnings})
}
