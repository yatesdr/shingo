// handlers_operator_actions.go — per-node operator actions on the
// material flow: request supply, release the bin (empty / partial /
// staged orders), RESUME a paused keep-staged keeper, SEND BACK and its
// CANCEL, a produce swap (/finalize) and the held-partials read. The
// two-robot staged-orders release goes through parseReleaseRequest +
// buildReleaseDisposition (handlers_release.go), the guard every release
// that carries a disposition shares.

package www

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine"
)

// writeMaterialRequestError turns a material-request refusal into a response
// the operator station can act on. An armed-changeover block
// (ChangeoverArmedError) ships an inline exit carrying the process's cancel
// URL, so the operator can clear it and retry without a refresh; its label
// says it cancels the WHOLE changeover (a node's own skip is the per-node
// exit). An advisory refusal answers quietly (writeAdvisoryRefusal); any
// other is a plain error. Every refusal of an operator REQUEST (consume and
// produce) is logged here; the auto-reorder sweep logs its own
// (demand_reconciler.go).
// Scar: edge-www-material-refusal-logged
func writeMaterialRequestError(w http.ResponseWriter, nodeID int64, kind string, err error) {
	log.Printf("operator %s request refused: node %d: %v", kind, nodeID, err)
	if armed, ok := errors.AsType[*engine.ChangeoverArmedError](err); ok {
		writeErrorWithExit(w, http.StatusBadRequest, armed.Error(), actionExit{
			Kind:  "cancel_changeover",
			URL:   fmt.Sprintf("/api/processes/%d/changeover/cancel", armed.ProcessID),
			Label: "Cancel changeover to " + armed.ToStyleName,
		})
		return
	}
	// An ADVISORY refusal is the system working, not a fault: the request was
	// declined because the thing it needed is already happening. `error` is
	// unchanged for every existing consumer; `notice` is additive and tells a
	// client that knows about it to render this quietly rather than in the
	// colour reserved for things that are broken.
	if advisory(err) {
		writeAdvisoryRefusal(w, err)
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

func (h *Handlers) apiRequestNodeMaterial(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	result, err := h.orchestration.RequestNodeMaterial(id, 1)
	if err != nil {
		writeMaterialRequestError(w, id, "material", err)
		return
	}
	writeJSONWithTrigger(w, r, result, "refreshMaterial")
}

func (h *Handlers) apiReleaseNodeEmpty(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	// The body's partial_count is the operator's declared remaining count (the
	// Production page's release prompt, production.js, always sends it), a
	// person's count by actor ("operator" when the body names none, as
	// apiRecordCount's), so a stale runtime cache cannot wipe a partial bin. A
	// body without one is refused: a release declares its count.
	var req struct {
		PartialCount *int   `json:"partial_count,omitempty"`
		Actor        string `json:"actor,omitempty"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.PartialCount == nil {
		writeError(w, http.StatusBadRequest, "partial_count is required")
		return
	}
	count := *req.PartialCount
	if count < 0 {
		writeError(w, http.StatusBadRequest, "partial_count must be >= 0")
		return
	}
	actor := req.Actor
	if actor == "" {
		actor = "operator"
	}
	if _, err = h.orchestration.ReleaseNodeWithRemainingUOP(id, 1, count, actor); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeActionOK(w, r, "refreshMaterial")
}

// apiReleaseNodeStagedOrders releases both orders of a two-robot swap in one
// call (Engine.ReleaseStagedOrders holds the order and idempotency). The body
// carries qty_by_part, so a two-robot release captures lineside buckets as
// the single-order path does, and a disposition, so SEND PARTIAL BACK returns
// the partially consumed bin to the supermarket. A body with no disposition
// maps to the zero value, which leaves the bin's manifest untouched at Core.
func (h *Handlers) apiReleaseNodeStagedOrders(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	// Body validation lives in parseReleaseRequest (handlers_release.go), the
	// guard every release that carries a disposition shares.
	req, err := parseReleaseRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	disp := buildReleaseDisposition(req)
	if err := h.orchestration.ReleaseStagedOrders(id, disp); err != nil {
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}

// apiRestartKeeper is a held keeper's RESTART tapped on the board: a person
// restarting that keeper at the position (engine.RestartKeeper). {keeper} is
// auto_reorder or keep_staged. Nothing is sent to the line.
func (h *Handlers) apiRestartKeeper(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	if err := h.orchestration.RestartKeeper(id, domain.Keeper(chi.URLParam(r, "keeper"))); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshMaterial")
}

// apiSendBack is SEND BACK on a tote press: {id} is the press's core position's
// process node, as every process-node route is keyed (engine.SendBack). The body
// carries the cart its line drew on the outside.
func (h *Handlers) apiSendBack(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	var body binSeen
	_ = json.NewDecoder(r.Body).Decode(&body) // no body at all is an old page's
	seen, err := body.drawn()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	result, err := h.orchestration.SendBack(id, seen)
	if err != nil {
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, result, "refreshMaterial")
}

// apiCancelSendBack is SEND BACK's CANCEL: it aborts the press's SEND BACK
// orders that have not moved (engine.CancelSendBack).
func (h *Handlers) apiCancelSendBack(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	n, err := h.orchestration.CancelSendBack(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]int{"cancelled": n}, "refreshMaterial")
}

// apiCancelRequest is the CANCEL on a line's card while its request waits for
// Core to take it (engine.CancelRequest). A shop-floor door like REQUEST, so
// it calls off only what the station can still call off itself.
func (h *Handlers) apiCancelRequest(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	n, err := h.orchestration.CancelRequest(id)
	if err != nil {
		writeRefusal(w, http.StatusBadRequest, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]int{"cancelled": n}, "refreshMaterial")
}

func (h *Handlers) apiRequestProduceSwap(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	// bin_id: the held partial the operator picked from the REQUEST list (a
	// finish-later claim); absent lets Core choose, oldest held first.
	var body struct {
		BinID int64 `json:"bin_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	result, err := h.orchestration.RequestProduceSwap(id, body.BinID)
	if err != nil {
		writeMaterialRequestError(w, id, "produce", err)
		return
	}
	writeJSONWithTrigger(w, r, result, "refreshMaterial")
}

// apiHeldPartials is Core's list of a part's held partials, oldest held first,
// for a finish-later claim's REQUEST: the operator may pick which one the
// swap fetches (its bin_id rides the request).
func (h *Handlers) apiHeldPartials(w http.ResponseWriter, r *http.Request) {
	payload := r.URL.Query().Get("payload")
	if payload == "" {
		writeError(w, http.StatusBadRequest, "payload is required")
		return
	}
	asker, ok := h.engine.(heldPartialsAsker)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "held partials cannot be asked from here")
		return
	}
	list, err := asker.HeldPartials(payload)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, list)
}

// heldPartialsAsker is what the held partials list asks of the engine beyond
// ServiceAccess: Core's answer to the held partials read-ask
// (engine.HeldPartials). Asserted, as holdMarker is, so ServiceAccess does not
// widen for it.
type heldPartialsAsker interface {
	HeldPartials(payloadCode string) ([]protocol.HeldPartial, error)
}
