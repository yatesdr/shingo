package www

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
)

// The audit read endpoints over bin_uop_ledger: one bin's timeline
// (apiAuditBinTimeline, which the material-flags page links) and the
// discrepancies (apiAuditDiscrepancies). Both take ?limit and ?offset for
// paging (parseAuditPaging); the store reads a limit outside 1..500 as 100,
// and offset defaults to 0.

func (h *Handlers) parseAuditPaging(r *http.Request) (limit, offset int) {
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			offset = n
		}
	}
	return limit, offset
}

// apiAuditBinTimeline returns the audit timeline for one bin.
//
//	GET /api/audit/bin/{id}[?limit=N&offset=M]
//
// Per-bin view shows before_uop, suggested_uop (in metadata for
// override rows), after_uop side-by-side — the visual diff of
// operator-vs-system disagreement.
func (h *Handlers) apiAuditBinTimeline(w http.ResponseWriter, r *http.Request) {
	binID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || binID <= 0 {
		h.jsonError(w, "bad bin id", http.StatusBadRequest)
		return
	}
	limit, offset := h.parseAuditPaging(r)
	rows, err := h.engine.AuditService().ListBinUOPByBin(binID, limit, offset)
	if err != nil {
		h.jsonError(w, "list audit: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, rows)
}

// apiAuditDiscrepancies returns the discrepancy ledger: bin_uop_ledger
// rows where the tracked count diverged from reality — dropped stale ticks,
// negative remaining, and release-empties that still carried counted parts,
// less those a catch-up's split took as used (audit.ListBinUOPDiscrepancies).
// A read-only view over bin_uop_ledger, not a separate ledger table.
//
//	GET /api/audit/discrepancies[?limit=N&offset=M]
func (h *Handlers) apiAuditDiscrepancies(w http.ResponseWriter, r *http.Request) {
	limit, offset := h.parseAuditPaging(r)
	rows, err := h.engine.AuditService().ListBinUOPDiscrepancies(limit, offset)
	if err != nil {
		h.jsonError(w, "list discrepancies: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, rows)
}
