package www

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/service"
)

// The edge-station identity surface. There is no "re-issue a uid to
// replacement hardware" call: re-issuing is the operator reading the existing
// uid off the list and typing it into the new Pi's shingoedge.yaml, which works
// because Core holds the value. All endpoints are auth-gated: enrolling,
// rebinding and removing a station are fleet operations, and renaming one shows
// on every board in the plant.

// handleEdgesAdmin renders the /edges Stations page, the operator's way to
// rename a station. The UI is on Core because the data is: display_name lives
// only in edge_registry, which Core owns, and an Edge-side field would mean a
// new cross-service read path, a screen blank during a partition, and a name
// stored locally, which must not happen. A registry read failure is shown: an
// empty list (nothing enrolled yet) is otherwise indistinguishable from it.
func (h *Handlers) handleEdgesAdmin(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{"Page": "edges", "CoreSchemaVersion": h.engine.NodeService().CoreSchemaVersion()}
	edges, err := h.engine.NodeService().ListEdges()
	if err != nil {
		data["RegistryError"] = err.Error()
	} else {
		data["Edges"] = edges
		// Feed and claims flags per station, plain text under its status: a
		// memory read and three statements a row (EdgeFeedFlags).
		flags := map[string][]string{}
		for _, e := range edges {
			if f := h.engine.EdgeFeedFlags(e.StationUID); len(f) > 0 {
				flags[e.StationUID] = f
			}
		}
		data["FeedFlags"] = flags
		clocks := map[string]*edgeClock{}
		for _, e := range edges {
			if c, ok := edgeClockFor(e); ok {
				clocks[e.StationUID] = &c
			}
		}
		data["Clocks"] = clocks
		versions := map[string]edgeVersion{}
		for _, e := range edges {
			versions[e.StationUID] = edgeVersionFor(e.Version)
		}
		data["Versions"] = versions
		// The stations Core has held a live era for, with the eras it holds
		// open below each one's own: one statement for every station. A read
		// that fails is said above the table, and logged; no station is then
		// shown on the old stream, which only the read can tell.
		held, err := h.engine.NodeService().HeldLogEras()
		if err != nil {
			log.Printf("edges page: read the log eras Core holds: %v", err)
			data["HeldErasError"] = err.Error()
		}
		logs := map[string]edgeLog{}
		for _, e := range edges {
			open, live := held[e.StationUID]
			logs[e.StationUID] = edgeLogFor(e, err == nil && !live, open)
		}
		data["Logs"] = logs
		// The log line's counts of draws placed on the Edge's word and of the
		// rule check's disagreements: one statement for every station. A read
		// that fails shows none (a nil map), and is logged.
		counts, err := h.engine.NodeService().CountLogVerdicts()
		if err != nil {
			log.Printf("edges page: count the stations' verdicts: %v", err)
		}
		data["Verdicts"] = counts
		// The rows of each station's log Core set aside, counted under its
		// applied row and listed below the table: one bounded statement for
		// every station (stationlog.SetAside). A read that fails is said above
		// the table, and logged: no station could then show its rows.
		aside, err := h.engine.NodeService().LogSetAside()
		if err != nil {
			log.Printf("edges page: read the rows set aside: %v", err)
			data["SetAsideError"] = err.Error()
		}
		data["SetAside"] = aside
		// Each era of a station's log Core closed, named under its era: one
		// statement for every station. A read that fails shows none (a nil
		// map), and is logged.
		closes, err := h.engine.NodeService().LogEraCloses()
		if err != nil {
			log.Printf("edges page: read the log eras Core closed: %v", err)
		}
		data["Closes"] = closes
		// The stations whose own log says they do not hear Core, each with
		// its last answer, under its status: one statement for every station.
		// A read that fails is said above the table, and logged: no station
		// could then show it.
		notHeard, err := h.engine.NodeService().StationsNotHearingCore()
		if err != nil {
			log.Printf("edges page: read which stations hear Core: %v", err)
			data["NotHeardError"] = err.Error()
		}
		since := map[string]*time.Time{}
		for uid, at := range notHeard {
			since[uid] = &at
		}
		data["NotHearingCore"] = since
		// The presses a silent station left that keep no bin's robot waiting any
		// more, under its status: one statement for every station. A read that
		// fails is said above the table, and logged, as who hears Core is.
		_, _, bootAt := runningBuild()
		silent, err := h.engine.NodeService().SilentPresses(time.Since(bootAt))
		if err != nil {
			log.Printf("edges page: read the presses of silent stations: %v", err)
			data["SilentPressesError"] = err.Error()
		}
		data["SilentPresses"] = silent
		data["EdgeFloor"] = protocol.FloorEdge
		data["FlushWindow"] = protocol.InventoryDeltaFlushWindow.String()
	}
	h.render(w, r, "edges.html", data)
}

// edgeClock is one station's clock offset as the Edges page shows it.
type edgeClock struct {
	Text    string // "+0.3 s": the edge's clock minus Core's
	Flagged bool   // the size is above the flush window
}

// edgeClockFor reads a station's clock offset off its registry row (written by
// its heartbeat). ok is false when no heartbeat has carried one. It is flagged
// above the Edge's flush window, the bound the deleted delta applier's lift
// time rule read (an offset that size could put a boundary tick on the wrong
// carrier); the log places a stroke by its verdict.
func edgeClockFor(e domain.RegistryEdge) (edgeClock, bool) {
	if e.ClockOffsetMS == nil {
		return edgeClock{}, false
	}
	off := time.Duration(*e.ClockOffsetMS) * time.Millisecond
	return edgeClock{
		Text:    fmt.Sprintf("%+.1f s", off.Seconds()),
		Flagged: off > protocol.InventoryDeltaFlushWindow || off < -protocol.InventoryDeltaFlushWindow,
	}, true
}

// edgeLog is one station's log line on the Edges page, as of its last
// heartbeat (the registry's log columns): Core's era and applied row (or the
// era Core holds open below its own that the Edge writes in, and its applied
// row there), and Behind, the Edge's head less the applied row. Old: on the
// old stream, never shown as zeros. NoLog: a last heartbeat with no log from a
// station Core does not know to be on the old stream (a log Edge's, starting).
// Answered false: a log Core has not answered. EdgeEra: the Edge writes in an
// era Core closed, so Behind is nil. Older: each era Core holds open below
// the Edge's, sent before it; the heartbeat names no head there, so Behind
// counts none of their rows and the page names each.
// PIN: TestEdgesPage_TheLogLineShowsEraAppliedAndBehind
// PIN: TestEdgesPage_AStationInAnEraCoreHoldsOpenShowsItsRowsArriving
// PIN: TestEdgesPage_BehindNamesAnOlderEraCoreHoldsOpen
// PIN: TestEdgesPage_ABeatWithNoLogIsTheOldStreamOnlyBeforeALiveEra
type edgeLog struct {
	Old      bool
	NoLog    bool
	Answered bool
	Era      int64
	Applied  int64
	Behind   *int64
	EdgeEra  *int64
	Older    []protocol.LogEraApplied
}

// edgeLogFor is e's log line, with oldStream, whether Core knows the station
// to be on the old stream (it has never held a live era for it,
// stationlog.HeldEras), and held, the eras Core holds open below its own.
func edgeLogFor(e domain.RegistryEdge, oldStream bool, held []protocol.LogEraApplied) edgeLog {
	switch {
	case e.LogEra == nil || e.LogHead == nil:
		return edgeLog{Old: oldStream, NoLog: !oldStream}
	case e.LogCoreEra == nil || e.LogApplied == nil:
		return edgeLog{}
	}
	l := edgeLog{Answered: true, Era: *e.LogCoreEra, Applied: *e.LogApplied}
	for _, o := range held {
		if o.Era < *e.LogEra {
			l.Older = append(l.Older, o)
		}
	}
	if *e.LogEra != *e.LogCoreEra {
		l.EdgeEra = e.LogEra
		return l
	}
	behind := max(*e.LogHead-*e.LogApplied, 0)
	l.Behind = &behind
	return l
}

// edgeVersion is one station's release as the Edges page shows it: the version
// its last register carried, marked Below when it is older than the oldest
// Edge this Core supports (protocol.FloorEdge). A version that names no release
// (a dev build, a bare sha) is shown as its text, never marked: it cannot be
// judged, so it is neither a finding nor a pass.
type edgeVersion struct {
	Text  string
	Below bool
}

func edgeVersionFor(version string) edgeVersion {
	return edgeVersion{Text: version, Below: protocol.CompareToFloor(version, protocol.FloorEdge) == protocol.FloorBelow}
}

// apiEdges lists enrolled stations, including the binding and conflict state.
//
// This is the read the replacement-hardware procedure runs.
func (h *Handlers) apiEdges(w http.ResponseWriter, r *http.Request) {
	edges, err := h.engine.NodeService().ListEdges()
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if edges == nil {
		edges = []domain.RegistryEdge{}
	}
	h.jsonOK(w, edges)
}

// apiEdgeEnroll mints a NEW station.
//
// POST /api/edges/enroll  {"display_name": "SPRINGFIELD / EDGE-2"}
//
// USE THIS ONLY FOR A STATION THAT DOES NOT EXIST YET. Enrolling replacement
// hardware would mint a second identity for one physical station and split its
// history at the moment of the swap — which is the failure the whole model
// exists to prevent, reached by the one route the model cannot block, namely
// somebody choosing the wrong action. The response says so; the field guide is
// in NodeService's enrollment comment.
func (h *Handlers) apiEdgeEnroll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DisplayName string `json:"display_name"`
	}
	// A missing/empty body is fine — display_name defaults to the uid.
	_ = json.NewDecoder(r.Body).Decode(&req)

	e, err := h.engine.NodeService().EnrollEdge(strings.TrimSpace(req.DisplayName))
	if errors.Is(err, service.ErrAlreadyEnrolled) {
		h.jsonError(w, "station uid already enrolled", http.StatusConflict)
		return
	}
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, map[string]any{
		"station_uid":  e.StationUID,
		"display_name": e.DisplayName,
		"next_step": "put `station_uid: " + e.StationUID + "` in that Pi's " +
			"/etc/shingo/shingoedge.yaml, remove any `group_id:` line under messaging.kafka, " +
			"and restart shingoedge",
	})
}

// apiEdgeRename sets the operator-facing display name.
//
// POST /api/edges/rename?uid=stn-…  {"display_name": "…"}
//
// SAFE, AND THAT IS THE POINT OF THE WHOLE CHANGE. Before v66 the operator
// string and the identity were one column, so this operation rewrote a key
// that orders, mission_telemetry, outbox, node_stations, cell_targets and the
// Edge's own backup manifest were built on — a plant stop caused by typing in
// a text box. Now it writes one column nothing reads but a person.
func (h *Handlers) apiEdgeRename(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.URL.Query().Get("uid"))
	if uid == "" {
		h.jsonError(w, "uid required", http.StatusBadRequest)
		return
	}
	var req struct {
		DisplayName string `json:"display_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.jsonError(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	ok, err := h.engine.NodeService().RenameEdge(uid, strings.TrimSpace(req.DisplayName))
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		h.jsonError(w, "no enrolled station with uid "+uid, http.StatusNotFound)
		return
	}
	h.jsonSuccess(w)
}

// apiEdgeClaim answers "what is this station?" for an Edge that introduced
// itself: POST /api/edges/claim?uid=stn-…  {"display_name": "…"}. A box can
// say it exists (it mints a uid and registers); which station it is, is a fact
// about the plant, supplied here by a person.
//
// It is not for replacement hardware: claiming the new row would split the
// station's history across two uids. Replacement hardware takes the existing
// uid onto the box, and the provisional row is removed once stale
// (apiEdgeRemove), not claimed.
func (h *Handlers) apiEdgeClaim(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.URL.Query().Get("uid"))
	if uid == "" {
		h.jsonError(w, "uid required", http.StatusBadRequest)
		return
	}
	var req struct {
		DisplayName string `json:"display_name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	ok, err := h.engine.NodeService().ClaimEdge(uid, strings.TrimSpace(req.DisplayName))
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		h.jsonError(w, "no station with uid "+uid, http.StatusNotFound)
		return
	}
	h.jsonSuccess(w)
}

// apiEdgeRemove removes a stale station: its claims, its feeds state, its
// derived loader rows and its registry row, audited to the signed-in user.
// POST /api/edges/remove?uid=stn-…
//
// Stale only, decided in the DELETE (registry.RemoveStale), so a page drawn
// while the station was stale cannot remove one that has heartbeated since:
// 409. A station removed by mistake registers fresh on its next heartbeat and
// reports its claims again, with no name.
// PIN: TestScenario_RemovedStationComesBack
func (h *Handlers) apiEdgeRemove(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.URL.Query().Get("uid"))
	if uid == "" {
		h.jsonError(w, "uid required", http.StatusBadRequest)
		return
	}
	err := h.engine.NodeService().RemoveEdge(uid, h.resolveActor(h.getUsername(r)))
	if errors.Is(err, service.ErrStationNotStale) {
		h.jsonError(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiEdgeRebind moves a station's binding to a new machine and clears its
// conflict record: POST /api/edges/rebind?uid=stn-…  {"hostname": "shingo-pi-2"}.
//
// It exists so the alarm can be turned off: a register never reassigns
// bound_hostname, so after a legitimate box replacement every register
// mismatches and conflict_at stays fresh, a signal people learn to ignore. It
// is an explicit act, not something a register does to itself. Omitting
// hostname takes the station's last-seen hostname, the replacement box.
func (h *Handlers) apiEdgeRebind(w http.ResponseWriter, r *http.Request) {
	uid := strings.TrimSpace(r.URL.Query().Get("uid"))
	if uid == "" {
		h.jsonError(w, "uid required", http.StatusBadRequest)
		return
	}
	var req struct {
		Hostname string `json:"hostname"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	hostname := strings.TrimSpace(req.Hostname)

	ns := h.engine.NodeService()
	if hostname == "" {
		e, err := ns.GetEdge(uid)
		if errors.Is(err, sql.ErrNoRows) {
			h.jsonError(w, "no enrolled station with uid "+uid, http.StatusNotFound)
			return
		}
		if err != nil {
			h.jsonError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		hostname = e.Hostname
	}
	ok, err := ns.RebindEdge(uid, hostname)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		h.jsonError(w, "no enrolled station with uid "+uid, http.StatusNotFound)
		return
	}
	h.jsonOK(w, map[string]any{"station_uid": uid, "bound_hostname": hostname})
}
