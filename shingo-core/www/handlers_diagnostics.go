package www

import (
	"errors"
	"log"
	"net/http"
	"strconv"

	"shingo/protocol"
	"shingo/protocol/debuglog"
	"shingocore/asks"
	"shingocore/dispatch"
	"shingocore/engine"
)

func (h *Handlers) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	cfg := h.engine.AppConfig()
	subsystem := r.URL.Query().Get("subsystem")
	anomalies, err := h.engine.Reconciliation().ListAnomalies()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	summary, err := h.engine.Reconciliation().Summary()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	recoveryActions, err := h.engine.Reconciliation().ListRecoveryActions(50)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	entries, logPage := pageLogEntries(h.debugLog.Entries(subsystem), page)
	version, commit, _ := runningBuild()
	data := map[string]any{
		"Page":                "logs", // DO NOT change — drives nav active state
		"Entries":             entries,
		"LogPage":             logPage,
		"Subsystems":          h.debugLog.Subsystems(),
		"Subsystem":           subsystem,
		"Anomalies":           anomalies,
		"Recon":               summary,
		"RecoveryActions":     recoveryActions,
		"FireAlarmEnabled":    cfg.FireAlarm.Enabled,
		"FireAlarmAutoResume": cfg.FireAlarm.AutoResumeDefault,
		"BuildVersion":        version,
		"BuildCommit":         commit,
	}
	h.render(w, r, "diagnostics.html", data)
}

// logPageSize is how many log rows the Logs page shows at a time.
const logPageSize = 100

// logPage says which rows of the log a page shows. Rows are counted from the
// newest: page 1 is rows 1–100, the newest. Older and Newer are the page
// numbers either side, 0 where there is none.
type logPage struct {
	Page, From, To, Total int
	Older, Newer          int
}

// pageLogEntries cuts one page out of the log, which arrives oldest first, and
// keeps that order inside the page (the table reads top to bottom in time). A
// page past the end shows the oldest page.
func pageLogEntries(all []debuglog.Entry, page int) ([]debuglog.Entry, logPage) {
	total := len(all)
	pages := (total + logPageSize - 1) / logPageSize
	if pages < 1 {
		pages = 1
	}
	if page < 1 {
		page = 1
	}
	if page > pages {
		page = pages
	}
	p := logPage{Page: page, Total: total}
	if total == 0 {
		return nil, p
	}
	p.From = (page-1)*logPageSize + 1
	p.To = min(page*logPageSize, total)
	if page < pages {
		p.Older = page + 1
	}
	if page > 1 {
		p.Newer = page - 1
	}
	return all[total-p.To : total-p.From+1], p
}

func (h *Handlers) apiHealthCheck(w http.ResponseWriter, r *http.Request) {
	fleetOK := false
	if err := h.engine.Fleet().Ping(); err == nil {
		fleetOK = true
	}
	dbOK := h.engine.HealthService().PingDB() == nil
	recon, err := h.engine.Reconciliation().Summary()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, map[string]any{
		"status":         recon.Status,
		"fleet":          fleetOK,
		"messaging":      h.engine.MsgClient().IsConnected(),
		"database":       dbOK,
		"reconciliation": recon,
	})
}

func (h *Handlers) apiReconciliation(w http.ResponseWriter, r *http.Request) {
	summary, err := h.engine.Reconciliation().Summary()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	anomalies, err := h.engine.Reconciliation().ListAnomalies()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, map[string]any{
		"summary":   summary,
		"anomalies": anomalies,
	})
}

func (h *Handlers) apiListDeadLetterOutbox(w http.ResponseWriter, r *http.Request) {
	msgs, err := h.engine.Reconciliation().ListDeadLetterOutbox(200)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, msgs)
}

func (h *Handlers) apiListRecoveryActions(w http.ResponseWriter, r *http.Request) {
	items, err := h.engine.Reconciliation().ListRecoveryActions(100)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, items)
}

func (h *Handlers) apiReplayOutbox(w http.ResponseWriter, r *http.Request) {
	id, ok := h.parseIDParam(w, r, "id")
	if !ok {
		return
	}
	if err := h.engine.Reconciliation().RequeueOutbox(id); err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

func (h *Handlers) apiRepairAnomaly(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action  string `json:"action"`
		OrderID int64  `json:"order_id"`
		BinID   int64  `json:"bin_id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}

	actor := h.getUsername(r)
	if actor == "" {
		actor = protocol.AuditActorUI
	}

	switch req.Action {
	case "reapply_completion":
		if req.OrderID == 0 {
			h.jsonError(w, "order_id is required", http.StatusBadRequest)
			return
		}
		if err := h.engine.Recovery().ReapplyOrderCompletion(req.OrderID, actor); err != nil {
			h.jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
	case "force_confirm_delivered":
		if req.OrderID == 0 {
			h.jsonError(w, "order_id is required", http.StatusBadRequest)
			return
		}
		if err := h.engine.Recovery().ForceConfirmDelivered(req.OrderID, actor); err != nil {
			h.jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
	case "release_terminal_claim":
		if req.BinID == 0 {
			h.jsonError(w, "bin_id is required", http.StatusBadRequest)
			return
		}
		if err := h.engine.Recovery().ReleaseTerminalBinClaim(req.BinID, actor); err != nil {
			h.jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
	case "release_staged_bin":
		if req.BinID == 0 {
			h.jsonError(w, "bin_id is required", http.StatusBadRequest)
			return
		}
		if err := h.engine.Recovery().ReleaseStagedBin(req.BinID, actor); err != nil {
			h.jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
	case "cancel_stuck_order":
		if req.OrderID == 0 {
			h.jsonError(w, "order_id is required", http.StatusBadRequest)
			return
		}
		if err := h.engine.Recovery().CancelStuckOrder(req.OrderID, actor); err != nil {
			h.jsonError(w, err.Error(), http.StatusBadRequest)
			return
		}
	case "recover_carried_bin":
		// The bins page's Return button: send the bin on this robot back to
		// where a claim declares it is used from (the cancel-return watch's
		// chooser). The one case here that DISPATCHES rather than rewriting
		// Core's bookkeeping: it puts a robot in motion, so its refusals are
		// surfaced verbatim rather than flattened to "could not repair".
		if req.BinID == 0 {
			h.jsonError(w, "bin_id is required", http.StatusBadRequest)
			return
		}
		order, detail, err := h.engine.Recovery().RecoverCarriedBin(req.BinID, actor)
		if err != nil {
			h.carriedBinNotOrdered(w, req.BinID, err)
			return
		}
		// THE ONLY CASE THAT ANSWERS WITH MORE THAN "ok", because it is the only
		// one that put a robot in motion. The detail names the destination and
		// which declaration chose it, and the person who pressed the button is
		// owed both — "why did it go there" is the question a misplaced bin
		// raises.
		h.jsonOK(w, map[string]any{
			"status":   "ok",
			"order_id": order.ID,
			"detail":   detail,
		})
		return
	default:
		h.jsonError(w, "unknown recovery action", http.StatusBadRequest)
		return
	}

	h.jsonSuccess(w)
}

// carriedBinNotOrdered answers a Recover press that made no order. A refusal is its
// reason, verbatim: each is a sentence written for a person, and Error() would wrap
// it in "bin 5 cannot be recovered by order right now:", which the operator's row
// already says. A home Core could not read is none, and the press is to be made again.
// PIN: TestApiRepairAnomaly_CarriedBinRefusalIsTheReasonVerbatim
// PIN: TestApiRepairAnomaly_AHomeThatDoesNotReadIsNotARefusal
func (h *Handlers) carriedBinNotOrdered(w http.ResponseWriter, binID int64, err error) {
	var refused *engine.CarriedBinNotRecoverable
	switch {
	case errors.As(err, &refused):
		h.jsonError(w, refused.Reason, http.StatusBadRequest)
	case errors.Is(err, dispatch.ErrHomeUnread):
		log.Printf("www: recover carried bin %d: %v", binID, err)
		h.jsonError(w, asks.CouldNot("read where the bin goes", err).Sentence, http.StatusInternalServerError)
	default:
		h.jsonError(w, err.Error(), http.StatusBadRequest)
	}
}
