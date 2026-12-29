package www

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"shingo/protocol"
	"shingoedge/logship"
)

func (h *Handlers) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	subsystem := r.URL.Query().Get("subsystem")
	summary, _ := h.engine.Reconciliation().Summary()
	reconAnomalies, _ := h.engine.Reconciliation().ListAnomalies()
	deadletters, _ := h.engine.Reconciliation().ListDeadLetterOutbox(50)
	entries, pager := logsPage(h.debugLog.Entries(subsystem), subsystem, requestedPage(r))
	data := map[string]any{
		"Page":           "logs",
		"Entries":        entries,
		"Pager":          pager,
		"Subsystems":     h.debugLog.Subsystems(),
		"Subsystem":      subsystem,
		"Recon":          summary,
		"ReconAnomalies": reconAnomalies,
		"Deadletters":    deadletters,
		"CoreLink":       h.diagnosticsCoreLink(),
		"StationLog":     h.diagnosticsStationLog(),
		"BuildVersion":   h.buildVersion,
		"BuildCommit":    h.buildCommit,
	}
	if f, ok := h.orchestration.(frozenReporter); ok {
		data["Frozen"] = f.Frozen()
	}
	h.renderTemplate(w, r, "diagnostics.html", data)
}

// stationLogView is the Diagnostics page's station log card: the shipper's
// state as a chip and its words for a person (logship.Status.Says, which
// opens "counts are not reaching Core" in every state where none does), the
// era the Edge writes in, the row Core holds it through, and how far behind.
type stationLogView struct {
	logship.Status
	Chip, Label string
}

// diagnosticsStationLog builds the card, or nil when the engine has no
// station log shipper.
// PIN: TestDiagnostics_ShowsTheStationLog
func (h *Handlers) diagnosticsStationLog() *stationLogView {
	l, ok := h.orchestration.(stationLogReporter)
	if !ok {
		return nil
	}
	st, ok := l.StationLogStatus()
	if !ok {
		return nil
	}
	v := &stationLogView{Status: st}
	switch st.State {
	case logship.StateShipping:
		v.Chip, v.Label = "chip-ok", "Reaching Core"
	case logship.StateStarting:
		v.Chip, v.Label = "chip-muted", "Starting"
	default:
		v.Chip, v.Label = "chip-err", "Not reaching Core"
	}
	return v
}

func (h *Handlers) apiReplayOutbox(w http.ResponseWriter, r *http.Request) {
	idStr := r.URL.Query().Get("id")
	if idStr == "" {
		http.Error(w, `{"error":"missing id"}`, http.StatusBadRequest)
		return
	}
	var id int64
	if _, err := fmt.Sscanf(idStr, "%d", &id); err != nil {
		http.Error(w, `{"error":"invalid id"}`, http.StatusBadRequest)
		return
	}
	// Refuse an expired envelope: Core's ingestor would discard it while the
	// row reads sent. The exp stamp is fixed at enqueue, and re-stamping it on
	// replay would be wrong for a snapshot subject.
	// PIN: TestReplayOutbox_RefusesExpiredEnvelope
	msg, err := h.engine.Reconciliation().GetOutboxMessage(id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && msg == nil) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no outbox message %d", id))
		return
	}
	// A delivered row is skipped by the requeue, so a replay would answer ok
	// and do nothing.
	if err == nil && msg.SentAt != nil {
		writeError(w, http.StatusConflict, fmt.Sprintf("already sent at %s — nothing to replay",
			msg.SentAt.UTC().Format(time.RFC3339)))
		return
	}
	if err == nil {
		if hdr, perr := protocol.ParseHeader(msg.Payload, []byte(h.engine.AppConfig().Messaging.SigningKey)); perr == nil && protocol.IsExpiredHeader(hdr) {
			age := time.Since(hdr.ExpiresAt).Round(time.Second)
			writeError(w, http.StatusConflict, fmt.Sprintf(
				"expired at %s, %s ago — cannot replay; Core drops an expired envelope "+
					"before any handler runs, so this would report success and change nothing",
				hdr.ExpiresAt.UTC().Format(time.RFC3339), age))
			return
		}
	}

	if err := h.engine.Reconciliation().RequeueOutbox(id); err != nil {
		http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

func (h *Handlers) apiRequestOrderStatusSync(w http.ResponseWriter, r *http.Request) {
	if err := h.engine.CoreSync().RequestOrderStatusSync(); err != nil {
		http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"status": "ok"})
}
