// handlers_operator_changeover.go — changeover ACTION endpoints
// (preview, start, cancel, release-wait, cutover, stage/evac/deliver
// per-node, switch-to-target).
//
// There is no "sequential cutover" endpoint. It was deleted with
// SequentialChangeoverCutover (owner ruling 2026-08-28): a sequential
// press cuts over with the two ordinary controls — the A/B flip and the
// per-node release — each carrying its own physical guard.
//
// Distinct from handlers_changeover.go, which renders the changeover
// PAGE and holds the view-DTO types (changeoverNodeView,
// changeoverViewData). Mirrors the engine-side operator_changeover_*.go
// family so action endpoints live near their engine entry points
// rather than in the operator-station catch-all.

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
// ONE call that releases every staged leg of this changeover.
//
// ── IT WAS DELETED, AND THAT WAS RIGHT AT THE TIME ─────────────────────────
//
// Its ancestor, apiReleaseChangeoverWait, was removed in 2026-08 as an HMI
// orphan — a registered route with no caller is a door nobody checks, and the
// note left behind said a future "Release All Ready Nodes" button would compose
// the engine methods again in a handler written for the button it serves. This
// is that handler, and the button is the one the floor described: a tool change
// is human work at the asset, and when the humans are done they say so ONCE.
//
// The alternative is what the sim measured on 2026-08-24: four legs staged, the
// per-node RELEASE refusing them, and the only working door being per-order
// release from a screen the operator is not standing at — four clicks, none of
// them in front of them.
//
// Body is the shared release shape (called_by required, optional disposition),
// so this endpoint inherits the same audit guard as every other release. The
// engine's per-slot rules are untouched: an evac leg carries the operator's
// disposition, a supply leg paired with one defers to its pickup, and a lone
// supply leg — which is what a cleared position's single order is — fires now.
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

// apiReleaseChangeoverWait WAS HERE, and is gone.
//
// It documented itself as an HMI orphan on 2026-05-10 and said the endpoint,
// handler and router registration were safe to remove together if neither of
// its two reasons for existing panned out "within a reasonable window". Three
// months on, neither did: no HMI surface posts to it, and the per-node scope it
// grew in the meantime was never wired to a button either. The operator board
// releases per node through /process-nodes/{id}/release-staged.
//
// A registered route with no caller is a door nobody checks. It still parses a
// body, still builds a disposition, and still fires the SSE broadcast — so it
// is reachable by anything that can reach the API, and it is the one release
// path no operator flow exercises.
//
// The ENGINE side stays: Engine.ReleaseChangeoverWait and
// ReleaseChangeoverWaitForNode keep Phase 2's evac-first sequencing and its
// pending-supply counter, and both are covered by tests. What is gone is the
// HTTP wrapper. A future "Release All Ready Nodes" button composes them again
// in a handler written for the button it serves.

// apiChangeoverGateStatus is the read-only "what is the changeover waiting
// on" endpoint behind the live panel. GET, no mutation, safe to poll.
//
// It exists because the gate's answer was previously only observable by
// ATTEMPTING a cutover and reading the 400 toast — so an operator watching a
// changeover that would not complete had no way to see why without clicking
// the one button that must not be clicked speculatively. Same computation,
// same blockers, no side effects.
//
// No active changeover is not an error: can_complete=true with an empty list,
// which the panel renders as "nothing pending".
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

// apiCompleteProcessProductionCutover is the operator's CUTOVER. It should
// answer "ok", and tell the stations, only for a cutover this press made
// (TestOperatorStations_CompleteProductionCutover_*).
//
// The engine's CUTOVER is a logged no-op when nothing is open, or when the
// changeover ends before its door takes it (CompleteProcessProductionCutover),
// and its internal callers rely on that. So the no-op is named here: with no
// changeover open the press is refused before the engine is asked, and after
// the engine returns, the changeover read open must be completed by a CUTOVER
// ("manual", the engine's triggeredManual; ...OpenChangeoverCutsOver fails if
// the two part). Ended any other way (the CATID monitor, Mark as running, a
// cancel) is refused with how it ended.
//
// Both refusals are 400, as this file's other doors answer a press with no
// changeover open (Retry, ABANDON, CANCEL). Its 409 is ABANDON's partner evac
// in flight, a press that passes once the evac lands; a changeover that ended
// does not come back.
//
// The engine's door takes no changeover id, so two races stay out of reach: a
// second station's CUTOVER of the same changeover inside this request reads
// "ok" on both presses, and a changeover that ends and is replaced by one the
// engine then cuts over is refused.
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
// process (operator.js eventConcerns). The start's payload is the changeover
// itself, which carries process_id too.
func changeoverAction(action string, processID int64) map[string]any {
	return map[string]any{"action": action, "process_id": processID}
}
