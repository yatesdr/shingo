// handlers_operator_changeover.go — changeover ACTION endpoints: preview,
// start, cancel, the changeover-wide release, cutover, the post-cutover
// flag, a node's Retry and abandon, switch-to-target, the gate status and
// the part-identity health reads. A sequential press has no cutover endpoint
// of its own: it cuts over through the per-node release, which flips the
// pair. handlers_changeover.go renders the changeover PAGE and holds its
// view types; these sit beside the engine's operator_changeover_*.go.

package www

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/engine/changeover"
	"shingoedge/release"
)

// The preview DTO (changeover.PreviewAction / PreviewSpec) lives in
// engine/changeover: the flow composer's preview returns the same actions,
// and one type serialised by two handlers cannot drift. It carries
// core_node_name beside node_name — the display name is free text, the core
// name is the identity the composer's picture is keyed by.

func (h *Handlers) apiPreviewProcessChangeover(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	var req struct {
		ToStyleID int64 `json:"to_style_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	plan, err := h.orchestration.PreviewChangeoverPlan(processID, req.ToStyleID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	dto := struct {
		Actions []changeover.PreviewAction `json:"actions"`
	}{Actions: make([]changeover.PreviewAction, 0, len(plan.Actions))}
	for _, a := range plan.Actions {
		dto.Actions = append(dto.Actions, changeover.ToPreviewAction(a))
	}
	writeJSON(w, dto)
}

func (h *Handlers) apiStartProcessChangeover(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	var req struct {
		ToStyleID int64  `json:"to_style_id"`
		CalledBy  string `json:"called_by"`
		Notes     string `json:"notes"`
		// FlowFingerprint is optional: the flow composer sends the fingerprint
		// its save returned, and the start is refused 409 stale — with zero
		// side effects — when the stored rows no longer match it. Absent,
		// today's behaviour, byte for byte.
		FlowFingerprint string `json:"flow_fingerprint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.FlowFingerprint != "" {
		// BEFORE StartProcessChangeover: its first step clears the
		// post-cutover flag, and a stale start must not run it.
		current, err := h.orchestration.FlowFingerprint(processID, req.ToStyleID)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if current != req.FlowFingerprint {
			writeFlowRefusal(w, engine.ErrFlowStale)
			return
		}
	}
	co, err := h.orchestration.StartProcessChangeover(processID, req.ToStyleID, req.CalledBy, req.Notes)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.eventHub.Broadcast(SSEEvent{Type: "changeover-update", Data: co})
	writeJSONWithTrigger(w, r, co, "refreshChangeover")
}

func (h *Handlers) apiCancelProcessChangeover(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}

	// Parse optional next_style_id for cancel-as-redirect
	var req struct {
		NextStyleID *int64 `json:"next_style_id,omitempty"`
	}
	// Body is optional — plain cancel has no body
	_ = json.NewDecoder(r.Body).Decode(&req)

	if req.NextStyleID != nil {
		if err := h.orchestration.CancelProcessChangeoverRedirect(processID, req.NextStyleID); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.eventHub.Broadcast(SSEEvent{Type: "changeover-update", Data: changeoverAction("redirected", processID)})
		writeJSONWithTrigger(w, r, map[string]string{"status": "ok", "action": "redirected"}, "refreshChangeover")
		return
	}

	if err := h.orchestration.CancelProcessChangeover(processID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.eventHub.Broadcast(SSEEvent{Type: "changeover-update", Data: changeoverAction("cancelled", processID)})
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshChangeover")
}

// apiGetPostCutoverFlag returns the process's post-cutover part-id verification
// flag, or {flagged:false} when none. Polled on station load so a flag raised
// while no one was looking still surfaces.
func (h *Handlers) apiGetPostCutoverFlag(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	flag, ok := h.orchestration.PostCutoverFlag(processID)
	if !ok {
		writeJSON(w, map[string]any{"flagged": false})
		return
	}
	writeJSON(w, map[string]any{"flagged": true, "flag": flag})
}

// apiConfirmPostCutoverFlag is the flag's Update CATID: the reported part joins
// the style the changeover set, and the flag clears. The corrective-changeover
// exit clears it on its own via StartProcessChangeover. The clear's event
// (EventChangeoverVerifyCleared) takes the banner down on every station.
func (h *Handlers) apiConfirmPostCutoverFlag(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	if err := h.orchestration.ConfirmPostCutoverFlag(processID); err != nil {
		writeCATIDPinError(w, err)
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshChangeover")
}

// apiDismissPostCutoverFlag is the flag's Dismiss: the flag clears with no pin
// written and nothing started. The request guard still refuses material for a
// part the running style does not run.
func (h *Handlers) apiDismissPostCutoverFlag(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	if err := h.orchestration.DismissPostCutoverFlag(processID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshChangeover")
}

// apiReleaseChangeoverProcess is the operator's "the setup is finished" click:
// one call that releases every staged leg of this changeover, because a tool
// change is human work at the asset and the people say once when it is done.
// A node_id (body or URL) narrows it to that node's task with the button's
// purpose: the station's per-node release buttons post that. The body is the
// shared release shape (parseReleaseRequest: a body required, an optional
// disposition). release.PlanChangeover decides each leg; the changeover-wide
// sweep declines a position the line still pulls from (needs_flip), which
// that node's own release flips.
// PIN: TestReleaseChangeoverProcess_ReleasesEveryLegAndReportsCounts
func (h *Handlers) apiReleaseChangeoverProcess(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	req, err := parseReleaseRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := h.orchestration.ReleaseChangeoverWaitFor(processID, req.NodeID, release.Purpose(req.Purpose), buildReleaseDisposition(req))
	if err != nil {
		// Partial failure surfaces as an error with the failing nodes named —
		// the engine joins them rather than reporting a success that left one
		// cell's material where it was.
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.eventHub.Broadcast(SSEEvent{Type: "changeover-update", Data: changeoverAction("release", processID)})
	writeJSONWithTrigger(w, r, res, "refreshChangeover")
}

// apiChangeoverGateStatus is the read-only "what is the changeover waiting
// on" read: the cutover gate's computation and blockers without pressing
// CUTOVER. GET, no mutation. No active changeover is not an error:
// can_complete=true with an empty list. Its caller is the desktop's Mark as
// running sheet (processes-desktop.js openRunningSheet), which names the
// blockers the switch goes past.
func (h *Handlers) apiChangeoverGateStatus(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	canComplete, blockers, err := h.orchestration.ChangeoverGateStatus(processID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if blockers == nil {
		blockers = []domain.Blocker{} // render as [] not null
	}
	writeJSON(w, map[string]any{
		"can_complete": canComplete,
		"blockers":     blockers,
	})
}

// apiCatidHealth returns one process's part-identity health items, worst
// first: {"items": [...]}, never null.
func (h *Handlers) apiCatidHealth(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	items, err := h.orchestration.CatidHealth(processID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []engine.CatidHealthItem{}
	}
	writeJSON(w, map[string]any{"items": items})
}

// apiCatidHealthSummary returns one line per process with any health item:
// its worst severity, its count, its red and amber counts (what the Processes
// list's row draws) and its worst item's headline.
func (h *Handlers) apiCatidHealthSummary(w http.ResponseWriter, r *http.Request) {
	rows, err := h.orchestration.CatidHealthSummary()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rows == nil {
		rows = []engine.CatidHealthSummary{}
	}
	writeJSON(w, rows)
}

// apiCompleteProcessProductionCutover is the operator's CUTOVER. It answers
// "ok", and tells the stations, only for a cutover this press made. The
// engine's CUTOVER is a logged no-op when nothing is open or the changeover
// ends before its door takes it, and its internal callers rely on that, so
// the no-op is named here: with none open the press is refused before the
// engine is asked, and after it returns, the changeover read open must be
// completed by a CUTOVER ("manual", the engine's triggeredManual), else it is
// refused with how it ended. Both refusals are 400. The engine's door takes
// no changeover id, so a second station's CUTOVER of the same changeover
// inside this request reads "ok" on both presses.
// PIN: TestOperatorStations_CompleteProductionCutover_OpenChangeoverCutsOver
// PIN: TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused
func (h *Handlers) apiCompleteProcessProductionCutover(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	open, err := h.orchestration.ChangeoverService().GetActive(processID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusBadRequest, "no changeover is open on this process: nothing to cut over")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := h.orchestration.CompleteProcessProductionCutover(processID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	co, err := h.orchestration.ChangeoverService().Get(open.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if refusal := cutoverNotMade(open.ID, co); refusal != "" {
		writeError(w, http.StatusBadRequest, refusal)
		return
	}
	h.eventHub.Broadcast(SSEEvent{Type: "changeover-update", Data: changeoverAction("cutover-complete", processID)})
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshChangeover")
}

// cutoverNotMade is the CUTOVER's refusal when the engine returned with
// changeover id (co, read after) not completed by a CUTOVER, or "" when it was.
func cutoverNotMade(id int64, co *domain.Changeover) string {
	switch {
	case co == nil:
		return fmt.Sprintf("changeover %d is gone: nothing to cut over", id)
	case co.State == domain.ChangeoverCancelled:
		return fmt.Sprintf("changeover %d was cancelled before this CUTOVER reached it: nothing to cut over", id)
	case co.State != domain.ChangeoverCompleted:
		return fmt.Sprintf("changeover %d is still open after the CUTOVER: nothing was cut over", id)
	case co.TriggeredBy != "manual":
		return fmt.Sprintf("changeover %d was completed (%s) before this CUTOVER reached it: nothing to cut over",
			id, triggeredByLabel(co.TriggeredBy))
	}
	return ""
}

// apiReplanChangeoverNode is a changeover node's Retry: the engine plans that
// one node as START does and orders it (ReplanChangeoverNode). Its refusals
// (a live order, a held Sequential side, a plan that fails) answer 400 with
// the reason, which the page's toast shows.
func (h *Handlers) apiReplanChangeoverNode(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	nodeID, err := parseID(r, "nodeID")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	if err := h.orchestration.ReplanChangeoverNode(processID, nodeID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.eventHub.Broadcast(SSEEvent{Type: "changeover-update", Data: changeoverAction("replan-node", processID)})
	writeActionOK(w, r, "refreshChangeover")
}

func (h *Handlers) apiSwitchNodeToTarget(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	nodeID, err := parseID(r, "nodeID")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	if err := h.orchestration.SwitchNodeToTarget(processID, nodeID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.eventHub.Broadcast(SSEEvent{Type: "changeover-update", Data: changeoverAction("switch-to-target", processID)})
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshChangeover")
}

// apiAbandonChangeoverNode is the operator exit from awaiting_material — a
// node task whose supply order Core parked for lack of material. Plain POST
// abandons both halves (refused 409 while the partner evac is fleet-active);
// ?accept_half=1 keeps the evac and cancels only the supply. Body-less by
// design so the template buttons can hx-post it like their siblings.
func (h *Handlers) apiAbandonChangeoverNode(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	nodeID, err := parseID(r, "nodeID")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	acceptHalf := r.URL.Query().Get("accept_half") == "1"
	if err := h.orchestration.AbandonChangeoverSupply(processID, nodeID, acceptHalf, "operator"); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, engine.ErrPartnerInFlight) {
			// Conflict, not a bad request: the request was well-formed but the
			// floor state forbids it right now. The toast tells the operator
			// their two real options (wait, or accept the half-swap).
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	h.eventHub.Broadcast(SSEEvent{Type: "changeover-update", Data: changeoverAction("supply-abandoned", processID)})
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshChangeover")
}

func (h *Handlers) apiSwitchOperatorStationToTarget(w http.ResponseWriter, r *http.Request) {
	processID, err := parseID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid process id")
		return
	}
	stationID, err := parseID(r, "stationID")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid station id")
		return
	}
	if err := h.orchestration.SwitchOperatorStationToTarget(processID, stationID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.eventHub.Broadcast(SSEEvent{Type: "changeover-update", Data: changeoverAction("switch-station-to-target", processID)})
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, "refreshChangeover")
}

// changeoverAction is a changeover-update's payload: what happened, and the
// process it happened on, so a station refetches only when it draws that
// process (operator-state.js eventConcerns). The start's payload is the changeover
// itself, which carries process_id too.
func changeoverAction(action string, processID int64) map[string]any {
	return map[string]any{"action": action, "process_id": processID}
}
