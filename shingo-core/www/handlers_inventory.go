package www

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/xuri/excelize/v2"
	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/domain"
	"shingocore/service"
)

// handleInventory renders /inventory: two tables (supermarket positions and
// lines), filled by apiInventoryLoop.
func (h *Handlers) handleInventory(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, "inventory.html", map[string]any{"Page": "inventory"})
}

// apiInventoryLoop is /inventory's one read (service.InventoryService.Loop):
// every (loader position, part) the threshold monitor watches with its in-loop
// UoP, threshold, provenance, cover, the calculator's inputs and coming; every
// claim of a running style at a line, consume and produce, with its bin, time
// left and coming; whether each row needs a look; and the bins that make a sum
// doubtful, the count marks it read them against from the display constants.
func (h *Handlers) apiInventoryLoop(w http.ResponseWriter, r *http.Request) {
	cfg := h.engine.AppConfig()
	disp := cfg.DisplayConstants()
	marks := service.LoopMarks{FarBelowZeroPct: disp.FarBelowZeroPct, OverRangePct: disp.OverRangePct}
	view, err := h.engine.InventoryService().Loop(r.Context(), clock.Now(), cfg.Sourceability.RateWindow, marks)
	if err != nil {
		h.jsonError(w, "inventory: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if ratios, rerr := h.engine.PayloadService().UOPRatios(); rerr != nil {
		log.Printf("inventory: payload ratios: %v", rerr)
	} else if len(ratios) > 0 {
		view.UOPRatios = ratios
	}
	h.jsonOK(w, view)
}

// apiSourceabilityEvents serves the persisted sourceability verdict-change
// history: when a (process, style) stopped being sourceable, what it was
// missing, and when it recovered.
//
// The monitor computes this diff every two minutes; persisting it is what lets
// a stock-out be read after the fact.
// Scar: www-sourceability-history-persisted
//
// ?since=<RFC3339> (default 7 days), ?process=, ?payload=, ?limit=.
func (h *Handlers) apiSourceabilityEvents(w http.ResponseWriter, r *http.Request) {
	since := clock.Now().UTC().AddDate(0, 0, -7)
	if v := r.URL.Query().Get("since"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			since = t.UTC()
		}
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	rows, err := h.engine.SourceabilityEvents(since,
		r.URL.Query().Get("process"), r.URL.Query().Get("payload"), limit)
	if err != nil {
		h.jsonError(w, "sourceability events: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if rows == nil {
		rows = []domain.SourceabilityEvent{}
	}
	h.jsonOK(w, map[string]any{"since": since, "events": rows})
}

// apiBuckets returns every lineside_buckets row as JSON: Core's mirror of the
// Edge's piles, active and stranded. Powers the "Lineside Buckets" section on
// the Bins page (bins-lineside.js). Read-only; Core never writes a pile.
func (h *Handlers) apiBuckets(w http.ResponseWriter, r *http.Request) {
	rows, err := h.engine.InventoryService().ListLinesideBuckets()
	if err != nil {
		h.jsonError(w, "Failed to load lineside buckets: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, rows)
}

func (h *Handlers) apiInventoryExport(w http.ResponseWriter, r *http.Request) {
	rows, err := h.engine.InventoryService().List()
	if err != nil {
		http.Error(w, "Failed to load inventory", http.StatusInternalServerError)
		return
	}
	ratios, err := h.engine.PayloadService().UOPRatios()
	if err != nil {
		// A failed read exports every count as it is, which is right at a
		// ratio of 1 and says so in the log otherwise.
		log.Printf("inventory export: payload ratios: %v", err)
	}

	f := excelize.NewFile()
	// excelize.File holds a temp-file backing store; not closing it leaks one
	// per export for the life of the process. Deferred rather than closed after
	// the write, so an early return added later cannot skip it.
	defer func() {
		if cerr := f.Close(); cerr != nil {
			log.Printf("inventory export: close workbook: %v", cerr)
		}
	}()
	sheet := "Inventory"
	f.SetSheetName("Sheet1", sheet)

	// Headers
	headers := []string{"Group", "Lane", "Node", "Zone", "Bin Label", "Bin Type", "Status", "In Transit", "Destination", "Payload Code", "Part Number", "Qty", "UOP Remaining", "Confirmed"}
	for i, hdr := range headers {
		c, _ := excelize.CoordinatesToCellName(i+1, 1)
		f.SetCellValue(sheet, c, hdr)
	}

	// Style the header row bold
	style, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	f.SetRowStyle(sheet, 1, 1, style)

	// Data rows
	for i, row := range rows {
		rn := i + 2
		f.SetCellValue(sheet, cell("A", rn), row.GroupName)
		f.SetCellValue(sheet, cell("B", rn), row.LaneName)
		f.SetCellValue(sheet, cell("C", rn), row.NodeName)
		f.SetCellValue(sheet, cell("D", rn), row.Zone)
		f.SetCellValue(sheet, cell("E", rn), row.BinLabel)
		f.SetCellValue(sheet, cell("F", rn), row.BinType)
		f.SetCellValue(sheet, cell("G", rn), row.Status)
		transit := ""
		if row.InTransit {
			transit = "Yes"
		}
		f.SetCellValue(sheet, cell("H", rn), transit)
		f.SetCellValue(sheet, cell("I", rn), row.Destination)
		f.SetCellValue(sheet, cell("J", rn), row.PayloadCode)
		f.SetCellValue(sheet, cell("K", rn), row.PartNumber)
		f.SetCellValue(sheet, cell("L", rn), row.Qty)
		// UOP Remaining is the bin's count in UoP: count ÷ its payload's ratio,
		// whole. Its parts are
		// in Qty. At a ratio of 1, and for a kit, it is the count.
		uopShown, _ := protocol.SplitUOP(row.UOPRemaining, ratios[row.PayloadCode])
		f.SetCellValue(sheet, cell("M", rn), uopShown)
		confirmed := ""
		if row.Confirmed {
			confirmed = "Yes"
		}
		f.SetCellValue(sheet, cell("N", rn), confirmed)
	}

	// Set reasonable column widths
	colWidths := map[string]float64{
		"A": 14, "B": 14, "C": 18, "D": 10, "E": 14, "F": 10, "G": 12,
		"H": 10, "I": 18, "J": 14, "K": 14, "L": 8, "M": 14, "N": 10,
	}
	for col, wd := range colWidths {
		f.SetColWidth(sheet, col, col, wd)
	}

	// Second sheet: lineside buckets. Same workbook so operators can
	// review both inventory views in one download. Read failures
	// degrade gracefully — the bins sheet still ships.
	h.appendLinesideBucketSheet(f, style)

	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", `attachment; filename="inventory.xlsx"`)
	// THE HEADERS ARE ALREADY SENT, so there is no status code left to change:
	// http.Error here would append its message to a half-written .xlsx and the
	// browser would save a corrupt file with a 200. Log it instead — a
	// truncated download the operator can see and retry, and a line naming why.
	if err := f.Write(w); err != nil {
		log.Printf("inventory export: write workbook to response: %v — the download is truncated", err)
	}
}

// appendLinesideBucketSheet adds the second sheet of the inventory export, one
// row per lineside pile, active or stranded.
//
// Read failures degrade gracefully and deliberately: the bins sheet still ships,
// which is the sheet the export is actually for. Same for a NewSheet failure --
// a workbook with one good sheet beats a 500.
func (h *Handlers) appendLinesideBucketSheet(f *excelize.File, headerStyle int) {
	bucketRows, err := h.engine.InventoryService().ListLinesideBuckets()
	if err != nil {
		return
	}
	const bucketSheet = "Lineside Buckets"
	if _, err := f.NewSheet(bucketSheet); err != nil {
		return
	}
	bucketHeaders := []string{"Cell", "Process", "Station", "Node", "Zone", "Payload Code", "State", "Qty"}
	for i, hdr := range bucketHeaders {
		c, _ := excelize.CoordinatesToCellName(i+1, 1)
		f.SetCellValue(bucketSheet, c, hdr)
	}
	f.SetRowStyle(bucketSheet, 1, 1, headerStyle)
	for i, br := range bucketRows {
		rn := i + 2
		f.SetCellValue(bucketSheet, cell("A", rn), br.GroupName)
		f.SetCellValue(bucketSheet, cell("B", rn), br.LaneName)
		f.SetCellValue(bucketSheet, cell("C", rn), br.StationUID)
		f.SetCellValue(bucketSheet, cell("D", rn), br.NodeName)
		f.SetCellValue(bucketSheet, cell("E", rn), br.Zone)
		f.SetCellValue(bucketSheet, cell("F", rn), br.PayloadCode)
		f.SetCellValue(bucketSheet, cell("G", rn), bucketStateLabel(br.State))
		f.SetCellValue(bucketSheet, cell("H", rn), br.Qty)
	}
}

// bucketStateLabel is a pile's state as the export sheet shows it: a stranded
// row is a count anomaly left at a cutover, and is labelled as one.
func bucketStateLabel(state string) string {
	if state == "stranded" {
		return "count anomaly at cutover"
	}
	return state
}

// cell builds a cell reference like "A2" from a column letter and row number.
func cell(col string, row int) string {
	return fmt.Sprintf("%s%d", col, row)
}

// apiKanbanLevels returns the keeper's last tick, one row per (group, bin type):
// the effective want, its base and the process driving it, the three
// populations it subtracted, and the kanban's want against its positions. Read
// by the Nodes page's group modal (nodes-kanban.js renderKeeperLevels); the path
// keeps its /inventory prefix. Every term is a column, not an "ok / low" pill:
// asks already out and carriers already coming have opposite remedies. Empty on
// a plant with no kanban and before the first tick; the section then does not
// appear.
func (h *Handlers) apiKanbanLevels(w http.ResponseWriter, r *http.Request) {
	h.jsonOK(w, h.engine.KanbanLineStates())
}
