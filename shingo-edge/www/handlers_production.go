package www

import (
	"context"
	"encoding/json"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/plc"
)

// enrichViewBinState stamps each tile's bin_state from the bins table this
// Edge holds (held, LocalNodeBins) while the table is current by the screens'
// rule (corecopy.CurrentAt): the row's carrier, and whether it holds parts
// (Stocked) and fewer than its part's capacity (Partial). Never a count: the
// row carries none (a held partial's declared count excepted, HeldUOP). With
// no table held, or an old one, no tile gets a bin_state, as when Core could
// not be read: this page has no "as of" to draw beside it. No call to Core.
func enrichViewBinState(held engine.NodeBinsState, now time.Time, views []domain.OperatorStationView) {
	if !held.Held {
		return
	}
	if _, old := corecopy.CurrentAt(held.ReceivedAt, held.ConfirmedAt, held.Restored, now); old {
		return
	}
	for i := range views {
		for j := range views[i].Nodes {
			row, ok := held.Rows[views[i].Nodes[j].Node.CoreNodeName]
			if !ok || views[i].Nodes[j].Node.CoreNodeName == "" {
				continue
			}
			// A bare cart's type is the marker Core stamps between the stages
			// of a two-stage unloader: bookkeeping, never an operator's word.
			// Only the bare flag travels to the pages
			// (TestEnrichViewBinState_BareCartCarriesNoMarkerCode).
			binTypeCode := row.BinTypeCode
			if row.Bare {
				binTypeCode = ""
			}
			stocked := row.Stocked
			views[i].Nodes[j].BinState = &domain.NodeBinState{
				BinID:             row.BinID,
				Epoch:             row.Epoch,
				BinLabel:          row.BinLabel,
				BinTypeCode:       binTypeCode,
				Bare:              row.Bare,
				PayloadCode:       row.PayloadCode,
				UOPRemaining:      row.HeldUOP,
				Manifest:          row.Manifest,
				ManifestConfirmed: row.ManifestConfirmed,
				Occupied:          row.Occupied,
				UOPCapacity:       row.UOPCapacity,
				HeldSince:         row.HeldSince,
				HeldFor:           row.HeldFor,
				Stocked:           &stocked,
				Partial:           row.Partial,
			}
		}
	}
}

// curtainTagCache is the one thing the curtain stamp needs from the PLC
// manager: the poll cache's reading of a tag.
type curtainTagCache interface {
	ReadTag(plcName, tagName string) (any, error)
}

// stampViewCurtainState sets each tile's CurtainOK from its CurtainPoints:
// absent when the tile has none, false when any does not read its release
// value in the PLC poll cache, true otherwise. It is the render half only:
// the interlock is the release verbs' gate (engine/release_load.go), which
// reads WarLink directly at the click, while this reads the cache and issues
// no query. Any read trouble (no manager, no cached value, a non-BOOL, no
// polarity chosen) stamps false, because the gate refuses each fail-closed.
// Every tag read here is watched (plc.Manager WatchCurtainTag), so a change
// of its reading nudges the boards.
func stampViewCurtainState(mgr *plc.Manager, nodes []domain.StationNodeView) {
	var cache curtainTagCache
	if mgr != nil {
		cache = mgr
	}
	for i := range nodes {
		points := nodes[i].CurtainPoints
		if len(points) == 0 {
			continue
		}
		if mgr != nil {
			for _, p := range points {
				if p.PLCName != "" && p.TagName != "" {
					mgr.WatchCurtainTag(p.PLCName, p.TagName)
				}
			}
		}
		ok := cache != nil
		for _, p := range points {
			if !ok {
				break
			}
			ok = curtainPointReleased(cache, p)
		}
		nodes[i].CurtainOK = &ok
	}
}

// curtainPointReleased reports whether one curtained node reads its release
// value in the cache.
func curtainPointReleased(cache curtainTagCache, p domain.CurtainPoint) bool {
	if p.SafeValue == nil || p.PLCName == "" || p.TagName == "" {
		return false
	}
	raw, err := cache.ReadTag(p.PLCName, p.TagName)
	if err != nil {
		return false
	}
	val, isBool := plc.CurtainBool(raw)
	return isBool && val == *p.SafeValue
}

// enrichViewContainmentTargets stamps each node a producing claim names as a
// containment destination with that claim's outbound (the release target a
// verified bin walks to), and each tile whose bin's payload Core holds
// contained with the CONTAINED chip, and each with an order of its own quality
// button or SEND BACK that waits for Core (ButtonWaits). Claims disagreeing about the outbound
// stamp nothing; the release verb refuses the same shape on its own. Core's
// half (group children, active flags) is read from the Edge's copy of the
// containment feed, never from Core; with no copy held it reads nothing and,
// when the Edge has containment claims, reports known false, which the
// station view says (domain.ContainmentKnown) and the Production page ignores.
// PIN: TestContainmentStamp_ReadsTheHeldCopyOnly
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func enrichViewContainmentTargets(eng ServiceAccess, views []domain.OperatorStationView) (known bool) {
	claims, err := eng.StyleService().ListContainmentClaims()
	if err != nil {
		return true
	}
	coverage := containmentCoverage(claims)
	// GROUP-AWARE MATCHING: a destination may be a node GROUP, whose bins sit
	// on the group's children (Core mints their names group-prefixed, so the
	// suffix matches too).
	kids, flagged, holds, known := containmentFromCore(eng, coverage)
	match := destinationHas(kids)
	for i := range views {
		for j := range views[i].Nodes {
			name := views[i].Nodes[j].Node.CoreNodeName
			// The bin ON the tile picks the outbound shown; a bin-less tile
			// resolves against the wildcard slot, which is only stamped when
			// the covering claims agree — nothing renders the target on a
			// bin-less tile, so this costs nothing either way.
			var binPayload string
			if bs := views[i].Nodes[j].BinState; bs != nil {
				binPayload = bs.PayloadCode
			}
			for dest, byPayload := range coverage {
				if !match(dest, name) {
					continue
				}
				if out, ok := byPayload[binPayload]; ok {
					views[i].Nodes[j].ContainmentReleaseTarget = out
					if bs := views[i].Nodes[j].BinState; bs != nil {
						views[i].Nodes[j].ContainmentHoldAt = holds[bs.BinID]
					}
					break
				}
			}
			// The CONTAINED chip: the tile's bin's payload is flagged
			// active on Core (markFlagged).
			if binPayload != "" && flagged[binPayload] {
				views[i].Nodes[j].ContainmentFlagged = true
			}
			if p := views[i].Nodes[j].Press; p == nil || p.Refused {
				if waits := views[i].Nodes[j].ButtonWaits(claims, match); waits != nil {
					views[i].Nodes[j].Press = waits
				}
			}
		}
	}
	return known || len(coverage) == 0
}

// destinationHas reports whether a containment destination is a node, or a group
// with it among kids, its children: Core names those by the group and the child,
// and a node may carry the child's own name.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func destinationHas(kids map[string][]string) func(dest, node string) bool {
	return func(dest, node string) bool {
		return dest == node || slices.ContainsFunc(kids[dest], func(k string) bool {
			return k == node || strings.HasSuffix(k, "."+node)
		})
	}
}

// containmentFromCore is Core's half of the containment stamp: the children of
// each covered destination that is a group, the payloads Core holds contained and
// when the hold on each bin at a destination was put on, from the Edge's copy of
// the containment feed and nothing else. No
// copy held is not known (a Core without the feed never sends one): no chip,
// and a tile under a group destination has no target.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func containmentFromCore(eng ServiceAccess, coverage map[string]map[string]string) (kids map[string][]string, flagged map[string]bool, holds map[int64]*time.Time, known bool) {
	kids = make(map[string][]string, len(coverage))
	flagged = make(map[string]bool)
	holds = make(map[int64]*time.Time)
	state, held := eng.LocalContainment()
	if !held {
		return kids, flagged, holds, false
	}
	for _, d := range state.Destinations {
		for _, b := range d.Bins {
			holds[b.BinID] = b.HoldAt
		}
		if _, covered := coverage[d.Node]; covered && len(d.Children) > 0 {
			kids[d.Node] = d.Children
		}
	}
	markFlagged(flagged, state.Containment)
	return kids, flagged, holds, true
}

// markFlagged adds the payloads whose containment flag is active. A tile whose
// bin's payload is flagged renders the CONTAINED chip: its next FG-bound
// delivery diverts automatically, and the operator sees that coming instead of
// being surprised by a robot headed somewhere unexpected.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func markFlagged(flagged map[string]bool, rows []engine.ContainmentRow) {
	for _, row := range rows {
		if row.Active {
			flagged[row.PayloadCode] = true
		}
	}
}

// containmentCoverage maps each containment destination and payload to the
// outbound destination its producing claims name, leaving out a payload whose
// claims disagree.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func containmentCoverage(claims []domain.NodeClaim) map[string]map[string]string {
	// Per (destination, payload): a shared hold group is legitimate, and the
	// bin's payload picks the outbound shown, as the release verb resolves
	// it. Two claims agreeing on the payload but not the outbound are a
	// config error that drops that payload's entry, not the destination's.
	coverage := map[string]map[string]string{}
	conflict := map[string]map[string]bool{}
	for _, c := range claims {
		dest, out := c.ContainmentDestination, c.OutboundDestination
		if dest == "" || out == "" {
			continue
		}
		payloads := c.AllowedPayloads() // empty = the wildcard: any payload
		if len(payloads) == 0 {
			payloads = []string{""}
		}
		for _, p := range payloads {
			if conflict[dest][p] {
				continue
			}
			if coverage[dest] == nil {
				coverage[dest] = map[string]string{}
			}
			if have, ok := coverage[dest][p]; ok {
				if have != out {
					if conflict[dest] == nil {
						conflict[dest] = map[string]bool{}
					}
					conflict[dest][p] = true
					delete(coverage[dest], p)
				}
				continue
			}
			coverage[dest][p] = out
		}
	}
	return coverage
}

func buildStationViews(ctx context.Context, eng ServiceAccess, activeProcess *domain.Process) []domain.OperatorStationView {
	if activeProcess == nil {
		return nil
	}
	stations, _ := eng.StationService().ListByProcess(activeProcess.ID)
	var views []domain.OperatorStationView
	for _, station := range stations {
		if ctx.Err() != nil {
			break
		}
		if view, err := eng.StationService().BuildView(ctx, station.ID); err == nil {
			views = append(views, *view)
		}
	}
	return views
}

// buildAllStationViews gathers station views across every process, used
// when the Production page "All Processes" option is selected. Each
// process's stations render in their own card just like the
// single-process view.
func buildAllStationViews(ctx context.Context, eng ServiceAccess) []domain.OperatorStationView {
	processes, _ := eng.ProcessService().List()
	var views []domain.OperatorStationView
	for _, p := range processes {
		if ctx.Err() != nil {
			break
		}
		stations, _ := eng.StationService().ListByProcess(p.ID)
		for _, station := range stations {
			if view, err := eng.StationService().BuildView(ctx, station.ID); err == nil {
				views = append(views, *view)
			}
		}
	}
	return views
}

// buildLinesideRows takes the stations the page already read for its screen
// links rather than reading them a second time.
func buildLinesideRows(eng ServiceAccess, stations []domain.Station) []linesideBucketRow {
	processList, _ := eng.ProcessService().List()
	allNodes, _ := eng.ProcessService().ListNodes()

	processName := make(map[int64]string, len(processList))
	for _, p := range processList {
		processName[p.ID] = p.Name
	}
	stationName := make(map[int64]string, len(stations))
	for _, s := range stations {
		stationName[s.ID] = s.Name
	}

	rows := make([]linesideBucketRow, 0)
	for _, n := range allNodes {
		buckets, err := eng.ProcessService().ListLinesideBucketsForNode(n.ID)
		if err != nil || len(buckets) == 0 {
			continue
		}
		for _, b := range buckets {
			row := linesideBucketRow{
				BucketID:    b.ID,
				NodeName:    n.Name,
				ProcessName: processName[n.ProcessID],
				PayloadCode: b.PayloadCode,
				Qty:         b.Qty,
				State:       b.State,
				Ratio:       max(eng.StationService().PartRatio(b.PayloadCode), 1),
			}
			if n.OperatorStationID != nil {
				row.StationName = stationName[*n.OperatorStationID]
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func (h *Handlers) handleProduction(w http.ResponseWriter, r *http.Request) {
	processes, _ := h.engine.ProcessService().List()
	activeProcess := resolveProcessFromQuery(r, processes)

	isAll := r.URL.Query().Get("process") == "all"

	var activeProcessID int64
	var currentStyleName, targetStyleName string

	var stationViews []domain.OperatorStationView
	if isAll {
		stationViews = buildAllStationViews(r.Context(), h.engine)
	} else {
		stationViews = buildStationViews(r.Context(), h.engine, activeProcess)
	}
	enrichViewBinState(h.engine.LocalNodeBins(), time.Now(), stationViews)
	enrichViewContainmentTargets(h.engine, stationViews)

	if activeProcess != nil {
		activeProcessID = activeProcess.ID
		if activeProcess.ActiveStyleID != nil {
			if style, err := h.engine.StyleService().Get(*activeProcess.ActiveStyleID); err == nil {
				currentStyleName = style.Name
			}
		}
		if activeProcess.TargetStyleID != nil {
			if style, err := h.engine.StyleService().Get(*activeProcess.TargetStyleID); err == nil {
				targetStyleName = style.Name
			}
		}
	}

	// Every operator screen on this Edge, loaders' boards included, for the
	// row of links across the top: a screen is a station row, and the display
	// route serves any of them. Nothing reads a station's enabled flag (the
	// display does not, and Processes lists and opens every screen), so none
	// is left out. The store's order: process name, then sequence, then name.
	screens, _ := h.engine.StationService().List()
	linesideRows := buildLinesideRows(h.engine, screens)

	shifts, _ := h.engine.ShiftService().List()
	shiftsJSON, _ := json.Marshal(shifts)
	if shiftsJSON == nil {
		shiftsJSON = []byte("[]")
	}
	// Today is the plant's (plantLocation), not the box's: time.Now() alone is
	// the OS zone, whose date is the wrong day between the two midnights. The
	// stored UTC buckets are reported in the plant zone, so the chart and its
	// title agree.
	todayStr := time.Now().In(plantLocation()).Format("2006-01-02")
	var hourlyCounts map[int]int64
	if isAll {
		// Sum hourly counts across all processes for the initial page load
		// so the Shift Production graph renders populated in "All Processes" mode.
		hourlyCounts = make(map[int]int64)
		for _, p := range processes {
			counts, err := h.engine.CounterService().HourlyTotals(p.ID, todayStr)
			if err != nil {
				continue
			}
			for hour, total := range counts {
				hourlyCounts[hour] += total
			}
		}
	} else {
		hourlyCounts, _ = h.engine.CounterService().HourlyTotals(activeProcessID, todayStr)
		if hourlyCounts == nil {
			hourlyCounts = make(map[int]int64)
		}
	}
	hourlyCountsJSON, _ := json.Marshal(hourlyCounts)
	if hourlyCountsJSON == nil {
		hourlyCountsJSON = []byte("{}")
	}

	processNodes, _ := h.engine.ProcessService().ListNodes()
	edge := make([]manualEdgeNode, 0, len(processNodes))
	for _, pn := range processNodes {
		edge = append(edge, manualEdgeNode{ID: pn.CoreNodeName, Desc: pn.Name})
	}
	nodesJSON, coreNodesJSON := h.manualOrderNodes(edge)

	data := map[string]any{
		"Page":             "production",
		"Processes":        processes,
		"ActiveProcessID":  activeProcessID,
		"IsAll":            isAll,
		"StationViews":     stationViews,
		"Screens":          screens,
		"CurrentStyle":     currentStyleName,
		"TargetStyle":      targetStyleName,
		"LinesideRows":     linesideRows,
		"ShiftsJSON":       template.JS(shiftsJSON),
		"HourlyCountsJSON": template.JS(hourlyCountsJSON),
		"TodayDate":        todayStr,
		"ProcessNodes":     processNodes,
		"NodesJSON":        nodesJSON,
		"CoreNodesJSON":    coreNodesJSON,
		"ManualRequests":   h.engine.LocalNodeBins().ManualRequests,
	}
	h.renderTemplate(w, r, "production.html", data)
}

// handleProductionPartial is the Production page's rows drawn again. The page asks
// with names=bin, as its script's Clear Bin names the bin its row drew. One loaded
// before the station was upgraded does not, and its script has no Clear Bin: its
// button posts by itself, and is told to refresh (errOldPage).
// PIN: TestBinPress_AnOldProductionPagesClearBin
func (h *Handlers) handleProductionPartial(w http.ResponseWriter, r *http.Request) {
	processes, _ := h.engine.ProcessService().List()
	activeProcess := resolveProcessFromQuery(r, processes)

	isAll := r.URL.Query().Get("process") == "all"

	var stationViews []domain.OperatorStationView
	if isAll {
		stationViews = buildAllStationViews(r.Context(), h.engine)
	} else {
		stationViews = buildStationViews(r.Context(), h.engine, activeProcess)
	}
	enrichViewBinState(h.engine.LocalNodeBins(), time.Now(), stationViews)
	enrichViewContainmentTargets(h.engine, stationViews)

	var activeProcessID int64
	if activeProcess != nil {
		activeProcessID = activeProcess.ID
	}

	data := map[string]any{
		"StationViews":    stationViews,
		"Processes":       processes,
		"ActiveProcessID": activeProcessID,
		"IsAll":           isAll,
		"OldPage":         r.URL.Query().Get("names") != "bin",
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.tmpl.ExecuteTemplate(w, "production-body", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (h *Handlers) apiListShifts(w http.ResponseWriter, r *http.Request) {
	shifts, err := h.engine.ShiftService().List()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, shifts)
}

func (h *Handlers) apiSaveShifts(w http.ResponseWriter, r *http.Request) {
	var shifts []struct {
		ShiftNumber int    `json:"shift_number"`
		Name        string `json:"name"`
		StartTime   string `json:"start_time"`
		EndTime     string `json:"end_time"`
	}
	if err := json.NewDecoder(r.Body).Decode(&shifts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// The UI sends the full desired shift set, so a removed row is absent and
	// absence is deletion. Only in-range numbers count as present: a body of
	// out-of-range rows alone is refused with nothing written, not read as
	// "delete every shift"; an empty array is "no shifts" and deletes them.
	// PIN: TestApiSaveShifts_AbsentShiftIsDeleted
	seen := make(map[int]bool, len(shifts))
	for _, s := range shifts {
		if s.ShiftNumber >= 1 && s.ShiftNumber <= 3 {
			seen[s.ShiftNumber] = true
		}
	}
	if len(shifts) > 0 && len(seen) == 0 {
		writeError(w, http.StatusBadRequest, "no shift_number in range 1-3")
		return
	}
	existing, err := h.engine.ShiftService().List()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, ex := range existing {
		if !seen[ex.ShiftNumber] {
			h.engine.ShiftService().Delete(ex.ShiftNumber)
		}
	}

	for _, s := range shifts {
		if s.ShiftNumber < 1 || s.ShiftNumber > 3 {
			continue
		}
		if s.StartTime == "" && s.EndTime == "" {
			h.engine.ShiftService().Delete(s.ShiftNumber)
			continue
		}
		if err := h.engine.ShiftService().Upsert(s.ShiftNumber, s.Name, s.StartTime, s.EndTime); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	h.requestBackup("shifts")
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true}`))
}

func (h *Handlers) apiGetHourlyCounts(w http.ResponseWriter, r *http.Request) {
	dateStr := r.URL.Query().Get("date")
	if dateStr == "" {
		dateStr = time.Now().In(plantLocation()).Format("2006-01-02")
	}
	processIDStr := r.URL.Query().Get("process_id")

	// "all" (or 0) sums hourly counts across every process.
	if processIDStr == "all" || processIDStr == "" || processIDStr == "0" {
		processes, _ := h.engine.ProcessService().List()
		combined := make(map[int]int64)
		for _, p := range processes {
			counts, err := h.engine.CounterService().HourlyTotals(p.ID, dateStr)
			if err != nil {
				continue
			}
			for hour, total := range counts {
				combined[hour] += total
			}
		}
		writeJSON(w, combined)
		return
	}

	processID, _ := strconv.ParseInt(processIDStr, 10, 64)
	if processID == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("{}"))
		return
	}

	counts, err := h.engine.CounterService().HourlyTotals(processID, dateStr)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, counts)
}
