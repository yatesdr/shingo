package www

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
		// memory read and two statements a row (EdgeFeedFlags).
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
// above the Edge's flush window: the lift's time rule compares the edge's
// window time with Core's lift time, so an offset that size can put a boundary
// tick on the wrong carrier.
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
