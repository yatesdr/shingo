package www

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"shingocore/fleet"
	"shingocore/globalparams"
)

// ── The Robots page's Global Parameter tab ─────────────────────────────────
//
// Read is public like every other robots read; the pull sits behind
// requireAuth with the robot controls, because it drives real robot traffic
// through the relay. Unlike the Device Config tab, the MATRIX IS NOT
// COMPUTED HERE — the master is a client-side dropdown and switching it must
// not refetch (the project's settled spec), so the GET ships the (value,
// own-default) pairs and the browser renders the states. The pull response
// carries the SAME row shape, so a row that lands mid-pull renders
// incrementally without a reload.
//
// READ-ONLY: no set/save/restore handler exists and none is added — the
// #4100/4101/4102 write family stays unwrapped (the June incident's
// discipline: shingo adds a view, not another write path onto the robots).

// apiRobotGlobalParams is GET /api/robots/global-params: the union view over
// every robot's latest stored pull. A robot never pulled has no column and
// no master entry — the dropdown lists only successfully pulled robots, so
// an unpulled master cannot be chosen; a robot the fleet no longer lists
// keeps its column from its stored pull (the deviceconfig rule: the page's
// question is fleet-wide).
func (h *Handlers) apiRobotGlobalParams(w http.ResponseWriter, r *http.Request) {
	pulls, err := h.engine.GlobalParamsService().LatestPulls(r.Context())
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	vehicles := make([]string, 0, len(pulls))
	seen := map[string]bool{}
	// The column set is the PULLED robots, in fleet order first; a robot
	// never pulled has no column and no master entry (the dropdown lists
	// only successfully pulled robots, so an unpulled master cannot be
	// chosen).
	for _, rs := range h.engine.GetAllCachedRobots() {
		if rs.VehicleID == "" || seen[rs.VehicleID] {
			continue
		}
		if _, ok := pulls[rs.VehicleID]; ok {
			seen[rs.VehicleID] = true
			vehicles = append(vehicles, rs.VehicleID)
		}
	}
	extra := []string{}
	for v := range pulls {
		if !seen[v] {
			extra = append(extra, v)
		}
	}
	sort.Strings(extra)
	vehicles = append(vehicles, extra...)
	// Column order is the fleet's natural order — AMR-02 before AMR-10 — the
	// deviceconfig lesson from the first live sitting (2026-11-20).
	sort.Slice(vehicles, func(i, j int) bool { return vehicleLess(vehicles[i], vehicles[j]) })

	// Fleet is every robot the cache lists — the PULL LOOP's walk list, so a
	// first-ever pull (nothing stored yet) still knows whom to walk.
	// (fleetRobots, not fleet: the package name fleet is load-bearing here.)
	fleetRobots := []string{}
	for _, rs := range h.engine.GetAllCachedRobots() {
		if rs.VehicleID != "" && !contains(fleetRobots, rs.VehicleID) {
			fleetRobots = append(fleetRobots, rs.VehicleID)
		}
	}
	sort.Slice(fleetRobots, func(i, j int) bool { return vehicleLess(fleetRobots[i], fleetRobots[j]) })

	// CanPull is the same type assertion the POST answers 501 with, surfaced
	// so the page's Pull button hides on a fleet (the simulator) that cannot
	// pull — the gate the handler comment promises.
	_, canPull := h.engine.Fleet().(fleet.GlobalParamsReader)
	view := globalparams.BuildView(vehicles, pulls)
	view.Fleet = fleetRobots
	view.CanPull = canPull
	h.jsonOK(w, view)
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// The pull's own guards — single-flight per tab and the SHARED server-owned
// relay gap. The gap is shared with the Device Config tab's pulls
// deliberately: whether the ~200 ms RoboKit request-gap is per-robot or
// fleet-wide has never been measured, and one shared start-slot is the
// conservative reading under either answer (sharing costs a little
// serialization latency; a second timestamp would double the relay rate).
// The gap paces STARTS, not completions — two tabs (or two users, one per
// tab) can hold two relay calls in flight at once; the single-flight
// mutexes are per tab, so the overlap is cross-tab only, and it is accepted
// (round 1, slate-wolverine F7 / indigo-kestrel #7: recorded here so the
// next reader does not re-derive it).
var globalParamsPullMu sync.Mutex // one pull end-to-end, process-wide

// apiRobotGlobalParamsPull is POST /api/robots/global-params/pull
// {"vehicle":"AMR-03"}: ONE robot end-to-end — relay fetch, parse, sanitize,
// persist — returning that robot's FULL row set so the page renders its rows
// incrementally as the fleet is walked (the settled spec: rows generate live
// during the pull; the page refreshes nothing at the end).
//
// The store write happens HERE, never in the adapter: adapters translate
// wire; policy (sanitize-before-store, the sha256 provenance) belongs to the
// handler where the layers meet.
func (h *Handlers) apiRobotGlobalParamsPull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Vehicle string `json:"vehicle"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Vehicle == "" {
		h.jsonError(w, "body must be {\"vehicle\": \"AMR-01\"}", http.StatusBadRequest)
		return
	}

	// A backend without the capability (the simulator) is a degraded tab,
	// not an error to paper over: the page gates its Pull button on the
	// same assertion and this answers any client that asks anyway.
	reader, ok := h.engine.Fleet().(fleet.GlobalParamsReader)
	if !ok {
		h.jsonError(w, "this fleet backend cannot pull global parameters", http.StatusNotImplemented)
		return
	}

	if !globalParamsPullMu.TryLock() {
		h.jsonError(w, "a global parameter pull is already running", http.StatusConflict)
		return
	}
	defer globalParamsPullMu.Unlock()

	waitRelayGap()
	raw, err := reader.ReadGlobalParams(body.Vehicle)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusBadGateway)
		return
	}

	set, skipped, err := globalparams.Parse(raw)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusBadGateway)
		return
	}
	if skipped > 0 {
		// Per-entry parse (round 1, indigo-kestrel #1): a malformed entry
		// costs one param, not one plugin — but it is never silent.
		noun := "entries"
		if skipped == 1 {
			noun = "entry"
		}
		log.Printf("www: globalparams pull %s: skipped %d malformed %s (firmware shape the parser does not know)",
			body.Vehicle, skipped, noun)
	}

	// CREDENTIALS NEVER REACH DISK — the family discipline. No
	// credential-keyed param has been measured on either model (2026-12-10,
	// both plants, both models: zero hits); the guard is for the day one
	// appears, and the measured fact is in the domain package's comment so
	// nobody mistakes the guard for evidence.
	globalparams.Sanitize(set)
	rows := set.Rows()

	// The full set is stored — option B: a parameter that differs between
	// robots only through firmware-default drift is at its own default on
	// every robot and would leave no trace in a modified-only store (the
	// live case was FG_ALAWYS_REPLAN). Filtering to modified rows happens
	// in the page, never here.
	//
	// The save runs on a cancel-proof context: the relay call is already
	// paid for by the time we get here, and a client that disconnected
	// mid-pull must not throw the answer away (round 1, indigo-kestrel #6;
	// the deviceconfig twin shares the shape — noted for its own stream).
	pulledAt := time.Now()
	sum := sha256.Sum256(raw)
	if err := h.engine.GlobalParamsService().SavePull(
		context.WithoutCancel(r.Context()), body.Vehicle, hex.EncodeToString(sum[:]), pulledAt, rows,
	); err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	modified := 0
	for _, row := range rows {
		if row.Modified() {
			modified++
		}
	}
	h.jsonOK(w, map[string]any{
		"vehicle":   body.Vehicle,
		"pulled_at": pulledAt,
		"params":    len(rows),
		"modified":  modified,
		"rows":      globalparams.WithDisplay(rows),
	})
}
