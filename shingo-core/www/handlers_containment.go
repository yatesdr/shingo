package www

// handlers_containment.go — the quality-containment API. The payload flag is
// Core-owned state (the divert in dispatch reads it), so its write lives
// here, session-gated like every other Core write. The Edge's containment
// screens render the containment feed's copy, not a read of this API.
//
// The per-bin hold has its own write: binQualityHold below, the
// bin.quality_hold ask's body (Doors.AskQualityHold), which the Edge's unhold
// of a stray asks (a station's hold and its release each ride the order that
// moves the bin). It sets or clears the bins.quality_hold marker (v100).

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"shingo/protocol"

	"shingocore/asks"
	"shingocore/service"
)

// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (h *Handlers) apiSetPayloadContainment(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PayloadCode string `json:"payload_code"`
		Active      bool   `json:"active"`
		Reason      string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.PayloadCode = strings.TrimSpace(req.PayloadCode)
	if req.PayloadCode == "" {
		h.jsonError(w, "payload_code is required", http.StatusBadRequest)
		return
	}
	by := h.getUsername(r)
	if by == "" {
		by = "unknown"
	}
	if err := h.engine.PayloadService().SetContainment(req.PayloadCode, req.Reason, by, req.Active); err != nil {
		// The no-routed-claims refusal is a 400 (operator-fixable config),
		// not a 500 — the message names the fix.
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// handlePayloadContainment is the payloads screen's form-POST toggle (the
// page's verbs are classic form POSTs with data-action-submit confirms; the
// JSON endpoint above exists for programmatic callers). Redirects back to the
// screen, which re-renders the new state.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (h *Handlers) handlePayloadContainment(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	payloadCode := strings.TrimSpace(r.FormValue("payload_code"))
	if payloadCode == "" {
		h.jsonError(w, "payload_code is required", http.StatusBadRequest)
		return
	}
	active := r.FormValue("active") == "true"
	reason := strings.TrimSpace(r.FormValue("reason"))
	by := h.getUsername(r)
	if by == "" {
		by = "unknown"
	}
	if err := h.engine.PayloadService().SetContainment(payloadCode, reason, by, active); err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/payloads", http.StatusSeeOther)
}

// binQualityHold is the hold's body, for the press p: the marker set or cleared,
// {"ok": true}. A clear that names the hold and the load the person saw is
// refused when either has changed since, with what the bin is now.
// No bin_id is a bad request. An id no bin has is refused with its sentence:
// nothing was held or cleared, and an ok over a write that matched nothing is
// an answer that is not one. The request names no node, so the refusal carries
// no rows.
func (d *Doors) binQualityHold(p press, req protocol.QualityHoldRequest) asks.Result {
	if req.BinID == 0 {
		return badRequest("bin_id is required")
	}
	if req.By == "" {
		req.By = "unknown"
	}
	what := "take the hold off"
	if req.Hold {
		what = "hold the bin"
	}
	done := map[string]bool{"ok": true}
	then := func(tx *sql.Tx) error { return p.taken(tx, done, nil, nil) }
	var err error
	if !req.Hold && req.Epoch != 0 && req.HoldAt != nil {
		err = d.engine.PayloadService().ClearSeenHold(req.BinID, req.Epoch, *req.HoldAt, then)
	} else {
		err = d.engine.PayloadService().SetBinHold(req.BinID, req.Hold, req.By, then)
	}
	switch {
	case err == nil:
		return accepted(done)
	case errors.Is(err, service.ErrHoldChanged):
		bin, err := d.engine.BinService().GetBin(req.BinID)
		switch {
		case err != nil:
			return asks.CouldNot("read the bin again", err)
		case bin.LoadEnded(req.Epoch):
			return refused(http.StatusConflict, bin.ChangedSentence())
		}
		return refused(http.StatusConflict, bin.HeldAgainSentence())
	case errors.Is(err, sql.ErrNoRows):
		return refused(http.StatusNotFound, "the bin is not known to Core — nothing was done")
	default:
		return asks.CouldNot(what, err)
	}
}
