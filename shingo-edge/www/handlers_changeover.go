package www

import (
	"fmt"
	"net/http"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
)

// changeoverNodeView enriches a ChangeoverNodeTask with claim details for display.
type changeoverNodeView struct {
	domain.NodeTask
	ProcessID      int64              `json:"process_id"`
	Situation      string             `json:"situation"`
	FromPayload    string             `json:"from_payload"`
	ToPayload      string             `json:"to_payload"`
	FromRole       protocol.ClaimRole `json:"from_role"`
	ToRole         protocol.ClaimRole `json:"to_role"`
	LastOrderError string             `json:"last_order_error,omitempty"`
	// BinReturn is, for the first linked order Core sent a bin-return notice
	// for, where each bin it left went: a line per bin, joined with " · ".
	// Display only.
	BinReturn string `json:"bin_return,omitempty"`
	// HeldFor is the Sequential partner whose new bin this position waits for,
	// which the row says in place of Retry (Engine.HeldForPartner).
	HeldFor string `json:"held_for,omitempty"`
}

// styleSourcingView is the changeover picker's per-style sourceability
// annotation, keyed by style name. Status is the gated verdict; Blocked marks a
// red style shown-but-unselectable; Note is the short operator hint (the missing
// payloads for red, the running-low payloads for yellow).
//
// Code is Core's RAW verdict, carried alongside Status because Status is display
// text — not_configured renders as "not set up", so a consumer switching on Status
// would be switching on a label. The operator station's changeover picker colours
// its buttons off Code; the admin page's <option> labels keep using Status.
type styleSourcingView struct {
	Status  string `json:"status"`
	Code    string `json:"code"`
	Blocked bool   `json:"blocked"`
	Note    string `json:"note"`
}

// stockNotChecked is the annotation for a verdict from a sourcing copy that is
// not current (corecopy.CurrentAt): it says nothing about stock now. Not blocked,
// whatever the verdict was: the start proceeds on it, as on no verdict.
var stockNotChecked = styleSourcingView{
	// OWNER-WORDS
	Status: "stock not checked",
	Code:   "unchecked",
}

// styleSourcingViews is both pickers' annotation of a process's styles, keyed
// by style name: each verdict as styleSourcingViewFrom draws it, or every one
// "stock not checked" when the copy they come from is not current.
func styleSourcingViews(states []protocol.SourcingState, current bool) map[string]styleSourcingView {
	out := make(map[string]styleSourcingView, len(states))
	for _, s := range states {
		if !current {
			out[s.StyleID] = stockNotChecked
			continue
		}
		out[s.StyleID] = styleSourcingViewFrom(s)
	}
	return out
}

func styleSourcingViewFrom(s protocol.SourcingState) styleSourcingView {
	v := styleSourcingView{Status: s.Status, Code: s.Status}
	switch s.Status {
	case "not_configured":
		// No claims means no verdict, so the picker cannot offer it. Blocked for
		// the same reason as red — unselectable — but the note says "not set up"
		// rather than naming payloads, because none are configured to name.
		v.Blocked = true
		v.Status = "not set up"
		v.Note = "no sourceability claims"
	case "red":
		v.Blocked = true
		if len(s.Missing) > 0 {
			v.Note = "missing " + strings.Join(s.Missing, ", ")
		}
	case "yellow":
		payloads := make([]string, 0, len(s.AtRisk))
		for _, r := range s.AtRisk {
			payloads = append(payloads, r.PayloadCode)
		}
		if len(payloads) > 0 {
			v.Note = "low: " + strings.Join(payloads, ", ")
		}
	case "green":
		// Selectable, no note — the only verdict that is affirmatively fine.
	default:
		// Fail closed: Status is an open string on the wire, so an Edge on a
		// newer Core can receive a verdict it does not know, and an unknown
		// verdict is not permission to change over.
		v.Blocked = true
		v.Note = "unrecognised sourcing verdict — update Edge"
	}
	return v
}

// changeoverStationView is a station's card on the Changeover page. Its badge
// is derived from its positions' tasks (stationBadge); nothing stores it.
type changeoverStationView struct {
	OperatorStationID int64
	StationName       string
	Badge             string
}

// stationBadge is a station card's words: how many of its positions are done
// by the cutover gate's rule (IsNodeTaskStateTerminal, so a released or an
// unchanged position counts), "1 of 2 positions done", or "no positions".
// Never "waiting", a node task's state on the rows beside it.
// PIN: TestStationBadge
func stationBadge(tasks []changeoverNodeView) string {
	done := 0
	for _, t := range tasks {
		if domain.IsNodeTaskStateTerminal(t.State, t.Situation) {
			done++
		}
	}
	switch len(tasks) {
	case 0:
		return "no positions"
	case 1:
		return fmt.Sprintf("%d of 1 position done", done)
	}
	return fmt.Sprintf("%d of %d positions done", done, len(tasks))
}

// changeoverViewData holds the common data loaded for changeover views.
type changeoverViewData struct {
	Styles           []domain.Style
	CurrentStyleName string
	ActiveChangeover *domain.Changeover
	Stations         []changeoverStationView
	NodeTaskMap      map[int64][]changeoverNodeView
	CentralNodeTasks []changeoverNodeView
	AllNodesComplete bool
	// SourcingByStyle annotates each selectable style with its sourceability
	// verdict (keyed by style name). Read from Edge's local cache — no Core
	// round-trip. Empty when the feed has no verdict for a style (no annotation);
	// "stock not checked" when the feed's copy is not current.
	SourcingByStyle map[string]styleSourcingView
	// GateBlockers is what the cutover gate is currently waiting on — the
	// live "waiting on:" panel. Empty means the gate would pass right now.
	//
	// Server-rendered into this partial rather than polled from
	// /changeover/gate-status, because #changeover-content already re-fetches
	// the whole partial on the SSE triggers; a second poll would be a second
	// source of truth for the same computation. The endpoint's one caller is
	// the desktop Processes page.
	GateBlockers []domain.Blocker
	// BinsKnown is the station sign's reading of the bins (NodeBinsState.
	// Reading): Start Changeover is grey until it holds. After a restart it
	// holds from the kept copy, and START asks Core.
	BinsKnown bool
}

func (h *Handlers) buildChangeoverViewData(activeProcess *domain.Process) changeoverViewData {
	var d changeoverViewData
	d.NodeTaskMap = map[int64][]changeoverNodeView{}

	if activeProcess == nil {
		d.AllNodesComplete = true
		return d
	}

	d.BinsKnown, _ = h.engine.LocalNodeBins().Reading()
	d.Styles, _ = h.engine.StyleService().ListByProcess(activeProcess.ID)
	// Annotate each style with its sourceability verdict from Edge's local cache
	// (the picker shows green/yellow selectable, red shown-but-blocked).
	d.SourcingByStyle = styleSourcingViews(h.engine.SourcingStateForProcess(activeProcess.Name))
	if activeProcess.ActiveStyleID != nil {
		if s, err := h.engine.StyleService().Get(*activeProcess.ActiveStyleID); err == nil {
			d.CurrentStyleName = s.Name
		}
	}
	d.ActiveChangeover, _ = h.engine.ChangeoverService().GetActive(activeProcess.ID)
	if d.ActiveChangeover != nil {
		// What the cutover gate is waiting on, computed by the same code the
		// cutover click runs. Errors are swallowed to nil: a failed read means
		// the panel shows nothing, never that the page breaks.
		_, d.GateBlockers, _ = h.orchestration.ChangeoverGateStatus(activeProcess.ID)
		allNodeTasks, _ := h.engine.ChangeoverService().ListNodeTasks(d.ActiveChangeover.ID)

		// Build map of processNodeID -> operatorStationID from process nodes
		processNodes, _ := h.engine.ProcessService().ListNodesByProcess(activeProcess.ID)
		nodeStationMap := make(map[int64]*int64, len(processNodes))
		for i := range processNodes {
			nodeStationMap[processNodes[i].ID] = processNodes[i].OperatorStationID
		}

		for _, task := range allNodeTasks {
			view := changeoverNodeView{
				NodeTask:  task,
				ProcessID: activeProcess.ID,
				Situation: task.Situation,
				HeldFor:   h.orchestration.HeldForPartner(d.ActiveChangeover, &task),
			}
			if task.FromClaimID != nil {
				if claim, err := h.engine.StyleService().GetClaim(*task.FromClaimID); err == nil {
					view.FromPayload = claim.PayloadCode
					view.FromRole = claim.Role
				}
			}
			if task.ToClaimID != nil {
				if claim, err := h.engine.StyleService().GetClaim(*task.ToClaimID); err == nil {
					view.ToPayload = claim.PayloadCode
					view.ToRole = claim.Role
				}
			}
			// Check linked orders for failures, and for a cancelled order's
			// bin-return notice.
			var linked []domain.Order
			for _, orderID := range []*int64{task.NextMaterialOrderID, task.OldMaterialReleaseOrderID} {
				if orderID != nil {
					if o, err := h.engine.OrderService().Get(*orderID); err == nil {
						linked = append(linked, *o)
						if o.Status == protocol.StatusFailed {
							view.LastOrderError = "Order " + o.UUID[:8] + " failed"
						}
					}
				}
			}
			lines := h.engine.OrderService().BinReturnLines(linked)
			for _, o := range linked {
				if ls := lines[o.ID]; len(ls) > 0 {
					view.BinReturn = strings.Join(ls, " · ")
					break
				}
			}
			stationID := nodeStationMap[task.ProcessNodeID]
			if stationID != nil {
				d.NodeTaskMap[*stationID] = append(d.NodeTaskMap[*stationID], view)
			} else {
				d.CentralNodeTasks = append(d.CentralNodeTasks, view)
			}
		}
		stationList, _ := h.engine.StationService().ListByProcess(activeProcess.ID)
		for _, st := range stationList {
			d.Stations = append(d.Stations, changeoverStationView{OperatorStationID: st.ID,
				StationName: st.Name, Badge: stationBadge(d.NodeTaskMap[st.ID])})
		}
	}

	d.AllNodesComplete = true
	for _, tasks := range d.NodeTaskMap {
		for _, t := range tasks {
			if !domain.IsNodeTaskStateTerminal(t.State, t.Situation) {
				d.AllNodesComplete = false
			}
		}
	}
	for _, t := range d.CentralNodeTasks {
		if !domain.IsNodeTaskStateTerminal(t.State, t.Situation) {
			d.AllNodesComplete = false
		}
	}

	return d
}

func (h *Handlers) handleChangeover(w http.ResponseWriter, r *http.Request) {
	processList, _ := h.engine.ProcessService().List()
	activeProcess := resolveProcessFromQuery(r, processList)

	d := h.buildChangeoverViewData(activeProcess)

	var activeProcessID int64
	if activeProcess != nil {
		activeProcessID = activeProcess.ID
	}

	var changeoverHistory []domain.Changeover
	if activeProcess != nil {
		changeoverHistory, _ = h.engine.ChangeoverService().List(activeProcess.ID)
		// Filter out the active changeover from history
		filtered := changeoverHistory[:0]
		for _, c := range changeoverHistory {
			if d.ActiveChangeover == nil || c.ID != d.ActiveChangeover.ID {
				filtered = append(filtered, c)
			}
		}
		changeoverHistory = filtered
	}
	data := map[string]any{
		"Page":              "changeover",
		"Processes":         processList,
		"ActiveProcess":     activeProcess,
		"ActiveProcessID":   activeProcessID,
		"Styles":            d.Styles,
		"CurrentStyle":      d.CurrentStyleName,
		"ActiveChangeover":  d.ActiveChangeover,
		"Stations":          d.Stations,
		"NodeTaskMap":       d.NodeTaskMap,
		"CentralNodeTasks":  d.CentralNodeTasks,
		"AllNodesComplete":  d.AllNodesComplete,
		"GateBlockers":      d.GateBlockers,
		"BinsKnown":         d.BinsKnown,
		"SourcingByStyle":   d.SourcingByStyle,
		"ChangeoverHistory": changeoverHistory,
	}
	h.renderTemplate(w, r, "changeover.html", data)
}

func (h *Handlers) handleChangeoverPartial(w http.ResponseWriter, r *http.Request) {
	processList, _ := h.engine.ProcessService().List()
	activeProcess := resolveProcessFromQuery(r, processList)

	d := h.buildChangeoverViewData(activeProcess)

	var activeProcessID int64
	if activeProcess != nil {
		activeProcessID = activeProcess.ID
	}

	data := map[string]any{
		"ActiveProcess":    activeProcess,
		"ActiveProcessID":  activeProcessID,
		"Styles":           d.Styles,
		"CurrentStyle":     d.CurrentStyleName,
		"ActiveChangeover": d.ActiveChangeover,
		"Stations":         d.Stations,
		"NodeTaskMap":      d.NodeTaskMap,
		"CentralNodeTasks": d.CentralNodeTasks,
		"AllNodesComplete": d.AllNodesComplete,
		"GateBlockers":     d.GateBlockers,
		"BinsKnown":        d.BinsKnown,
		"SourcingByStyle":  d.SourcingByStyle,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.tmpl.ExecuteTemplate(w, "changeover-body", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
