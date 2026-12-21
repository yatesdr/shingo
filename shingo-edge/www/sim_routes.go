//go:build sim

package www

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"shingo/protocol/clock"
	"shingoedge/plc/simwarlink"
	"shingoedge/simrig"
)

// registerSimRoutes adds the dev-only sim control endpoints (the live speed
// toggle) on the edge — the edge owns its own SimClock, which paces the fake
// PLC counters, so the dev top-strip changes both core and edge speed. Compiled
// only into -tags sim builds; the non-sim stub is a no-op.
func (h *Handlers) registerSimRoutes(r chi.Router) {
	r.Get("/sim/status", h.apiSimStatus)
	r.Post("/sim/speed", h.apiSimSetSpeed)
	r.Post("/sim/seed-production-demo", h.apiSimSeedProductionDemo)
	r.Post("/sim/seed-loader-graphs", h.apiSimSeedLoaderGraphs)
	r.Post("/sim/clear-hourly-counts", h.apiSimClearHourlyCounts)
	r.Post("/sim/curtain", h.apiSimCurtain)
	r.Post("/sim/catid", h.apiSimCATID)
	r.Post("/sim/program-change", h.apiSimProgramChange)
	r.Post("/sim/counting-slot", h.apiSimCountingSlot)
	r.Post("/sim/pause-loading", h.apiSimPauseLoading)
	r.Post("/sim/unreadable", h.apiSimUnreadable)
	r.Get("/sim/line", h.apiSimLine)
	r.Get("/sim/overrun", h.apiSimOverrunList)
	r.Post("/sim/overrun", h.apiSimOverrun)
	r.Get("/sim/rig", h.apiSimRigStatus)
	r.Post("/sim/rig", h.apiSimRigArm)
	r.Delete("/sim/rig", h.apiSimRigDisarm)
	r.Post("/sim/rig/edge-backup", h.apiSimRigEdgeBackup)
	r.Post("/sim/rig/edge-restore", h.apiSimRigEdgeRestore)
}

// apiSimStatus reports the edge sim-clock speed + simulated time.
func (h *Handlers) apiSimStatus(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{"sim": true, "has_clock": false}
	if sc := clock.AsSimClock(); sc != nil {
		resp["has_clock"] = true
		resp["speed"] = sc.Speed()
		// Requested vs effective: SetSpeed clamps against max_speed, so a
		// crank past the cap otherwise reports plain success at a speed the
		// clock is not running. Reporting both lets the dev top-strip say
		// "asked N, running M" instead of silently disagreeing with itself.
		resp["requested_speed"] = sc.RequestedSpeed()
		resp["max_speed"] = sc.MaxSpeed()
		resp["sim_now"] = sc.Now().UTC().Format(time.RFC3339)
		resp["epoch"] = sc.Epoch().UTC().Format(time.RFC3339)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// apiSimSetSpeed changes the edge sim speed multiplier live via SimClock.SetSpeed.
// The re-pacing PLC tickers pick up the new rate on their next cycle, so the
// production counter rate changes without a restart.
func (h *Handlers) apiSimSetSpeed(w http.ResponseWriter, r *http.Request) {
	// Accept ?speed=N (a no-body POST is a CORS "simple request", so the dev
	// top-strip on the core page can set the edge's speed cross-origin without a
	// preflight) or a JSON body {"speed": N}.
	speed := 0.0
	if q := r.URL.Query().Get("speed"); q != "" {
		speed, _ = strconv.ParseFloat(q, 64)
	} else {
		var body struct {
			Speed float64 `json:"speed"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		speed = body.Speed
	}
	if speed <= 0 || speed > 100000 {
		http.Error(w, "speed must be in (0, 100000]", http.StatusBadRequest)
		return
	}
	sc := clock.AsSimClock()
	if sc == nil {
		http.Error(w, "no sim clock installed", http.StatusServiceUnavailable)
		return
	}
	sc.SetSpeed(speed)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":              true,
		"speed":           sc.Speed(),
		"requested_speed": sc.RequestedSpeed(),
		"max_speed":       sc.MaxSpeed(),
	})
}

// apiSimSeedProductionDemo inserts hourly chart data so the /production page
// has a populated Shift Production graph. Sim builds only — call once via
//
//	curl -X POST http://localhost:8081/sim/seed-production-demo
//
// Re-running is safe: hourly_counts are wiped+reinserted for today. It no
// longer seeds lineside piles: a pile exists only for parts a bin paid for,
// and a seeded one would be stock no bin gave up.
func (h *Handlers) apiSimSeedProductionDemo(w http.ResponseWriter, r *http.Request) {
	today := time.Now().Format("2006-01-02")

	// Make sure 3 default shifts exist so the chart renders even on a
	// fresh dev DB. Upsert is idempotent.
	_ = h.engine.ShiftService().Upsert(1, "1st Shift", "06:00", "14:00")
	_ = h.engine.ShiftService().Upsert(2, "2nd Shift", "14:00", "22:00")
	_ = h.engine.ShiftService().Upsert(3, "3rd Shift", "22:00", "06:00")

	// Seed hourly counts across ALL processes with varying volumes so
	// both per-process and "All Processes" graph views have data.
	processesSeeded, countsErr := h.engine.CounterService().SeedDemoHourlyCountsAllProcesses(today)

	resp := map[string]any{
		"ok":               countsErr == nil,
		"date":             today,
		"processes_seeded": processesSeeded,
		"shifts_seed":      true,
	}
	if countsErr != nil {
		resp["counts_error"] = countsErr.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// apiSimSeedLoaderGraphs clears hourly counts for all processes, then
// seeds the three loader processes (LOADER-CLIP, LOADER-COMP,
// LOADER-STUD) with 500 parts per shift (1500 total per process)
// spread unevenly across 24 hours. Sim builds only.
//
// Call via:
//
//	curl -X POST http://localhost:8081/sim/seed-loader-graphs
func (h *Handlers) apiSimSeedLoaderGraphs(w http.ResponseWriter, r *http.Request) {
	today := time.Now().Format("2006-01-02")

	_ = h.engine.ShiftService().Upsert(1, "1st Shift", "06:00", "14:00")
	_ = h.engine.ShiftService().Upsert(2, "2nd Shift", "14:00", "22:00")
	_ = h.engine.ShiftService().Upsert(3, "3rd Shift", "22:00", "06:00")

	// Find the three loader processes by name.
	processes, _ := h.engine.ProcessService().List()
	styles, _ := h.engine.StyleService().List()

	targetNames := map[string]bool{
		"LOADER-CLIP": true,
		"LOADER-COMP": true,
		"LOADER-STUD": true,
	}

	// Also clear hourly counts for ALL processes first so the old
	// seed data doesn't pollute the graph.
	for _, p := range processes {
		_ = h.engine.CounterService().SeedDemoHourlyCountsClear(p.ID, today)
	}

	type result struct {
		Name   string `json:"name"`
		ID     int64  `json:"id"`
		Total  int64  `json:"total"`
		Status string `json:"status"`
	}
	var results []result

	for _, p := range processes {
		if !targetNames[p.Name] {
			continue
		}
		var styleID int64
		for _, st := range styles {
			if st.ProcessID == p.ID {
				styleID = st.ID
				break
			}
		}
		if styleID == 0 {
			results = append(results, result{Name: p.Name, ID: p.ID, Status: "no style found"})
			continue
		}
		err := h.engine.CounterService().SeedDemoHourlyCountsForProcess(p.ID, styleID, today)
		if err != nil {
			results = append(results, result{Name: p.Name, ID: p.ID, Status: err.Error()})
		} else {
			results = append(results, result{Name: p.Name, ID: p.ID, Total: 1500, Status: "ok"})
		}
	}

	resp := map[string]any{
		"ok":      true,
		"date":    today,
		"results": results,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// apiSimClearHourlyCounts wipes all hourly_counts rows for today across
// every process, removing all injected demo data from the Shift
// Production graph. Sim builds only.
//
// Call via:
//
//	curl -X POST http://localhost:8081/sim/clear-hourly-counts
func (h *Handlers) apiSimClearHourlyCounts(w http.ResponseWriter, r *http.Request) {
	today := time.Now().Format("2006-01-02")
	processes, _ := h.engine.ProcessService().List()
	cleared := 0
	for _, p := range processes {
		if err := h.engine.CounterService().SeedDemoHourlyCountsClear(p.ID, today); err == nil {
			cleared++
		}
	}
	resp := map[string]any{
		"ok":                true,
		"date":              today,
		"processes_cleared": cleared,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// apiSimCurtain sets a light curtain's BOOL tag in the fake WarLink: the sim's
// stand-in for the cell's bypass button. Body {"plc_name", "tag_name",
// "value"}; the node's curtain setting (POST /process-nodes/{id}/curtain-setting)
// names the tag and the value that allows a release.
func (h *Handlers) apiSimCurtain(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PLCName string `json:"plc_name"`
		TagName string `json:"tag_name"`
		Value   *bool  `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PLCName == "" || body.TagName == "" || body.Value == nil {
		http.Error(w, "want {plc_name, tag_name, value}", http.StatusBadRequest)
		return
	}
	mgr := h.engine.PLCManager()
	if mgr == nil {
		http.Error(w, "no PLC manager", http.StatusServiceUnavailable)
		return
	}
	if err := mgr.WriteTagDirect(r.Context(), body.PLCName, body.TagName, *body.Value); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"plc_name": body.PLCName, "tag_name": body.TagName, "value": *body.Value})
}

// apiSimCATID sets a process's part-identity tag (CATID) in the fake WarLink:
// the sim's stand-in for a die change, which a plant's PLC publishes in the
// process's MES struct beside the counter. Body {"plc_name", "tag_name",
// "value"}; the CATID monitor reads it as it reads a plant's.
func (h *Handlers) apiSimCATID(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PLCName string `json:"plc_name"`
		TagName string `json:"tag_name"`
		Value   *int64 `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PLCName == "" || body.TagName == "" || body.Value == nil {
		http.Error(w, "want {plc_name, tag_name, value}", http.StatusBadRequest)
		return
	}
	mgr := h.engine.PLCManager()
	if mgr == nil {
		http.Error(w, "no PLC manager", http.StatusServiceUnavailable)
		return
	}
	if err := mgr.WriteTagDirect(r.Context(), body.PLCName, body.TagName, simwarlink.Identity(*body.Value)); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"plc_name": body.PLCName, "tag_name": body.TagName, "value": *body.Value})
}

// apiSimProgramChange changes the program of a process in the fake WarLink:
// the sim's stand-in for a cell switching parts. Body {"plc_name", "tag_name"
// (the process's counter), "value" (the new identity), "mode"}. "drain" stops
// loading, lets the line count out, then sets the identity and resets the
// counter; "forced" does both at once and leaves the loads in flight to count
// out under the new identity. A process with no identity_tag is refused.
func (h *Handlers) apiSimProgramChange(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PLCName string `json:"plc_name"`
		TagName string `json:"tag_name"`
		Value   *int64 `json:"value"`
		Mode    string `json:"mode"`
	}
	err := json.NewDecoder(r.Body).Decode(&body)
	var change any
	if err == nil && body.Value != nil {
		switch body.Mode {
		case "drain":
			change = simwarlink.ProgramChange(*body.Value)
		case "forced":
			change = simwarlink.ForcedChange(*body.Value)
		}
	}
	if change == nil || body.PLCName == "" || body.TagName == "" {
		http.Error(w, `want {plc_name, tag_name, value, mode: "drain"|"forced"}`, http.StatusBadRequest)
		return
	}
	mgr := h.engine.PLCManager()
	if mgr == nil {
		http.Error(w, "no PLC manager", http.StatusServiceUnavailable)
		return
	}
	if err := mgr.WriteTagDirect(r.Context(), body.PLCName, body.TagName, change); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"plc_name": body.PLCName, "tag_name": body.TagName, "value": *body.Value, "mode": body.Mode})
}

// apiSimCountingSlot moves a process's count to another slot of its MES struct
// in the fake WarLink: the sim's stand-in for a program edit that counts the
// part on a sibling slot. Body {"plc_name", "tag_name" (the process's counter
// as the sim config names it), "slot" (1-5)}: that slot's Prod_Counter_0N ticks
// from then and its CATID_0N reads the part; the slot counted until then
// stops, its CATID left as is. A process whose counter is not a slot of an MES
// struct, and a slot outside the struct, are refused by the fake (502).
func (h *Handlers) apiSimCountingSlot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PLCName string `json:"plc_name"`
		TagName string `json:"tag_name"`
		Slot    *int   `json:"slot"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PLCName == "" || body.TagName == "" || body.Slot == nil {
		http.Error(w, "want {plc_name, tag_name, slot}", http.StatusBadRequest)
		return
	}
	mgr := h.engine.PLCManager()
	if mgr == nil {
		http.Error(w, "no PLC manager", http.StatusServiceUnavailable)
		return
	}
	if err := mgr.WriteTagDirect(r.Context(), body.PLCName, body.TagName, simwarlink.CountingSlot(*body.Slot)); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"plc_name": body.PLCName, "tag_name": body.TagName, "slot": *body.Slot})
}

// apiSimPauseLoading pauses or resumes the loading of a process's line in the
// fake WarLink: the sim's stand-in for the cell's loading stopping while the
// line runs on. Body {"plc_name", "tag_name" (the process's counter as the sim
// config names it), "paused"}: paused, no load enters, the line counts out
// until it is empty and the counter then stands; resumed, loading goes on. A
// tag no sim process counts on is refused by the fake (502).
func (h *Handlers) apiSimPauseLoading(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PLCName string `json:"plc_name"`
		TagName string `json:"tag_name"`
		Paused  *bool  `json:"paused"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PLCName == "" || body.TagName == "" || body.Paused == nil {
		http.Error(w, "want {plc_name, tag_name, paused}", http.StatusBadRequest)
		return
	}
	mgr := h.engine.PLCManager()
	if mgr == nil {
		http.Error(w, "no PLC manager", http.StatusServiceUnavailable)
		return
	}
	if err := mgr.WriteTagDirect(r.Context(), body.PLCName, body.TagName, simwarlink.PauseLoading(*body.Paused)); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"plc_name": body.PLCName, "tag_name": body.TagName, "paused": *body.Paused})
}

// apiSimUnreadable makes a tag of the fake WarLink unreadable or readable
// again: the sim's stand-in for a counter the Edge cannot read while its line
// runs on. Body {"plc_name", "tag_name", "on"}: on, the poll reads the tag
// with an error (the counted poll's read_failed stop) on a PLC that stays
// connected; off, it reads again with every stroke made meanwhile. A tag the
// PLC does not publish is refused by the fake (502).
// PIN: TestSimUnreadable_RouteMakesATagUnreadableAndReadable
func (h *Handlers) apiSimUnreadable(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PLCName string `json:"plc_name"`
		TagName string `json:"tag_name"`
		On      *bool  `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PLCName == "" || body.TagName == "" || body.On == nil {
		http.Error(w, "want {plc_name, tag_name, on}", http.StatusBadRequest)
		return
	}
	mgr := h.engine.PLCManager()
	if mgr == nil {
		http.Error(w, "no PLC manager", http.StatusServiceUnavailable)
		return
	}
	if err := mgr.WriteTagDirect(r.Context(), body.PLCName, body.TagName, simwarlink.Unreadable(*body.On)); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"plc_name": body.PLCName, "tag_name": body.TagName, "on": *body.On})
}

// apiSimLine reads every sim process's line among the PLCs the Edge has
// discovered: {"lines": [{plc_name, tag_name, loads, loads_by_identity,
// in_flight, identity, counter, slot, slots, paused}]}, the loads a run checks
// the carts against.
func (h *Handlers) apiSimLine(w http.ResponseWriter, r *http.Request) {
	mgr := h.engine.PLCManager()
	if mgr == nil {
		http.Error(w, "no PLC manager", http.StatusServiceUnavailable)
		return
	}
	lines := []simwarlink.ProcessLine{}
	for _, name := range mgr.PLCNames() {
		if v, err := mgr.ReadTagDirect(r.Context(), name, simwarlink.LineTag); err == nil {
			pl, _ := v.([]simwarlink.ProcessLine)
			lines = append(lines, pl...)
		}
	}
	writeJSON(w, map[string]any{"lines": lines})
}

// apiSimOverrun sets or clears a PLC's overrun switch in the fake WarLink: with
// it on, the fake PLC keeps counting while its process's produce seat is full or
// holds no carrier, the cell an operator runs parts to the table with
// (engine.SimMachineReady). Body {"plc_name", "on"}; a PLC with no counter is
// refused.
func (h *Handlers) apiSimOverrun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PLCName string `json:"plc_name"`
		On      *bool  `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PLCName == "" || body.On == nil {
		http.Error(w, "want {plc_name, on}", http.StatusBadRequest)
		return
	}
	mgr := h.engine.PLCManager()
	if mgr == nil {
		http.Error(w, "no PLC manager", http.StatusServiceUnavailable)
		return
	}
	if err := mgr.WriteTagDirect(r.Context(), body.PLCName, simwarlink.OverrunTag, simwarlink.Overrun(*body.On)); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"plc_name": body.PLCName, "on": *body.On})
}

// apiSimOverrunList lists the PLCs whose overrun switch is on, among the PLCs
// the Edge has discovered: {"plcs": [names, sorted]}, empty when none.
func (h *Handlers) apiSimOverrunList(w http.ResponseWriter, r *http.Request) {
	mgr := h.engine.PLCManager()
	if mgr == nil {
		http.Error(w, "no PLC manager", http.StatusServiceUnavailable)
		return
	}
	on := []string{}
	for _, name := range mgr.PLCNames() {
		if v, err := mgr.ReadTagDirect(r.Context(), name, simwarlink.OverrunTag); err == nil && v == true {
			on = append(on, name)
		}
	}
	writeJSON(w, map[string]any{"plcs": on})
}

// apiSimRigArm arms one of the Edge's rigs (simrig.Default), which acts on
// the next words from Core it matches. Body {"action": "drop" | "delay" |
// "kill", "kind" (a message type or a data subject), and to narrow it "node",
// "bin", "order"; "count" (default 1); "delay" (a Go duration on the sim
// clock, for a delay)}, or {"action": "kill-mid-poll", "statement": N}, which
// kills the next counted poll that reaches its statement N+1 before it.
// Answers the rig as armed; a spec that cannot fire as named is refused (400).
func (h *Handlers) apiSimRigArm(w http.ResponseWriter, r *http.Request) {
	var body struct {
		simrig.Spec
		Delay string `json:"delay"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "want {action, kind, node, bin, order, ask, count, delay, statement}: "+err.Error(), http.StatusBadRequest)
		return
	}
	spec := body.Spec
	if body.Delay != "" {
		d, err := time.ParseDuration(body.Delay)
		if err != nil {
			http.Error(w, "delay: "+err.Error(), http.StatusBadRequest)
			return
		}
		spec.Delay = d
	}
	st, err := simrig.Default.Arm(spec)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, st)
}

// apiSimRigStatus lists every rig armed since the last disarm: {"rigs":
// [{id, spec, delay_ms, fired, done, armed_at}]}. A rig with fired 0 has not
// met a word it matches.
func (h *Handlers) apiSimRigStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"rigs": simrig.Default.Status()})
}

// apiSimRigDisarm disarms every rig and answers them as they stood; the Edge
// logs each one that had not acted on all its words.
func (h *Handlers) apiSimRigDisarm(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"rigs": simrig.Default.Disarm()})
}

// apiSimRigEdgeBackup takes a backup through the Edge's own backup run and
// keeps it under a name (backup.Service.SimBackupNow, in the directory the sim
// keeps backups in). Body {"name"}. Answers {"name", "key"}.
func (h *Handlers) apiSimRigEdgeBackup(w http.ResponseWriter, r *http.Request) {
	name, ok := h.simRigBackupName(w, r)
	if !ok {
		return
	}
	key, err := h.backup.SimBackupNow(r.Context(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("%s edge backup %q taken: %s", simrig.LogPrefix, name, key)
	writeJSON(w, map[string]any{"name": name, "key": key})
}

// apiSimRigEdgeRestore stages the backup taken under a name through the
// Edge's own restore (backup.Service.StageRestore, as the Configuration page
// stages one): the next boot puts it in place (backup.ApplyPendingRestore).
// Body {"name"}. Answers {"name", "key"}.
func (h *Handlers) apiSimRigEdgeRestore(w http.ResponseWriter, r *http.Request) {
	name, ok := h.simRigBackupName(w, r)
	if !ok {
		return
	}
	key := h.backup.SimBackupKey(name)
	if err := h.backup.StageRestore(r.Context(), key); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	log.Printf("%s edge restore %q staged: %s; the next boot applies it", simrig.LogPrefix, name, key)
	writeJSON(w, map[string]any{"name": name, "key": key})
}

// simRigBackupName reads the backup rig's {"name"}, answering the request
// itself when there is none or no backup service.
func (h *Handlers) simRigBackupName(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		http.Error(w, "want {name}", http.StatusBadRequest)
		return "", false
	}
	if h.backup == nil {
		http.Error(w, "no backup service", http.StatusServiceUnavailable)
		return "", false
	}
	return body.Name, true
}
