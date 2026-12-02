package www

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	"shingocore/engine"
	"shingocore/fleet"
	"shingocore/service"
)

// ── The Robots page's Fleet and Maintenance tabs ───────────────────────────
//
// Reads are public, like every other robots read; the writes sit behind
// requireAuth with the robot controls. Every write leaves an audit row in the
// engine (the setup, the call-over, the release).

// hoursPriorDays is the Fleet tab's history span before today. The only value
// the page asks for; the parameter exists so a reader of the API can ask for
// another, bounded by the service.
const hoursPriorDays = 7

// apiRobotHours is the Fleet tab's history: per robot, today and the prior
// days, summed from the hourly record in the plant's zone (Q-004).
// GET /api/robots/hours?days=7
func (h *Handlers) apiRobotHours(w http.ResponseWriter, r *http.Request) {
	days := hoursPriorDays
	if s := r.URL.Query().Get("days"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			h.jsonError(w, "days must be a whole number", http.StatusBadRequest)
			return
		}
		days = n
	}
	view, err := h.engine.NodeService().RobotHoursAt(plantLocation, time.Now(), days)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	h.jsonOK(w, view)
}

// maintenanceRobotLine is one robot on the Maintenance tab: the robot's state
// as the fleet reports it, why it cannot be called over now ("" when it can),
// and its open call when it is in maintenance.
type maintenanceRobotLine struct {
	VehicleID string                    `json:"vehicle_id"`
	Battery   float64                   `json:"battery"`
	State     string                    `json:"state"`
	Refusal   string                    `json:"refusal"`
	Open      *service.MaintenanceCallView `json:"open,omitempty"`
}

// maintenancePage is GET /api/robots/maintenance's answer.
type maintenancePage struct {
	Setup  service.MaintenanceSetupView `json:"setup"`
	Robots []maintenanceRobotLine       `json:"robots"`
	Open   []service.MaintenanceCallView `json:"open"`
	Calls  []service.MaintenanceCallView `json:"calls"`
	Since  time.Time                     `json:"since"`
}

// handleMaintenanceKiosk is the Maintenance tab's chromeless wall page: the
// same panel at its own URL, for a shop-floor monitor. Reads are public like
// every kiosk; the writes stay behind sign-in, and signed out the buttons
// render disabled.
// GET /maintenance-kiosk
func (h *Handlers) handleMaintenanceKiosk(w http.ResponseWriter, r *http.Request) {
	h.renderBare(w, "kiosk-maintenance.html", map[string]any{
		"Authenticated": h.getUsername(r) != "",
	})
}

// apiRobotMaintenance is the Maintenance tab's read.
//
// THE REFUSAL IS THE POST'S. Each robot's refusal is engine.CallRefusal over
// the same facts CallOver judges, so a disabled CALL OVER button's reason and
// the words a POST refuses with are one sentence. The one input that can
// differ is the robot's status: the page reads the robot cache, CallOver the
// latest poll, and the two disagree only about a robot the fleet stopped
// listing, which CallOver refuses as "not in the fleet's latest report".
// GET /api/robots/maintenance
func (h *Handlers) apiRobotMaintenance(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	rec, err := h.engine.NodeService().MaintenanceRecordAt(plantLocation, now)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	setup := rec.Setup

	openByVehicle := map[string]*service.MaintenanceCallView{}
	for i := range rec.Open {
		c := rec.Open[i]
		openByVehicle[c.VehicleID] = &c
	}

	out := maintenancePage{
		Setup: setup, Open: rec.Open, Calls: rec.Calls, Since: rec.Since,
	}
	cached := map[string]fleet.RobotStatus{}
	for _, rs := range h.engine.GetAllCachedRobots() {
		cached[rs.VehicleID] = rs
	}
	for vid, rs := range cached {
		line := maintenanceRobotLine{
			VehicleID: vid, Battery: rs.BatteryLevel, State: robotStateWord(rs),
			Open: openByVehicle[vid],
		}
		line.Refusal = engine.CallRefusal(rs, line.Open != nil, setup.MinBattery)
		out.Robots = append(out.Robots, line)
	}
	sort.Slice(out.Robots, func(i, j int) bool { return out.Robots[i].VehicleID < out.Robots[j].VehicleID })
	if out.Robots == nil {
		out.Robots = []maintenanceRobotLine{}
	}
	h.jsonOK(w, out)
}

// robotStateWord is one word for the fleet's own state of a robot, for the
// tab's table. The words are the pop-up's.
func robotStateWord(rs fleet.RobotStatus) string {
	switch {
	case !rs.Connected:
		return "not connected"
	case rs.Emergency:
		return "emergency stop"
	case rs.IsError:
		return "in error"
	case rs.Busy:
		return "on a task"
	case rs.Charging:
		return "charging"
	case !rs.Available:
		return "not dispatchable"
	}
	return "idle"
}

// apiRobotMaintenanceSetup saves the plant's call-over pick list. A refusal is
// the config page's shape, {ok: false, error, errors: {field: msg}}, so the
// setup block draws each message under its row (points.<i> under point i).
// POST /api/robots/maintenance/setup {points[], min_battery}
func (h *Handlers) apiRobotMaintenanceSetup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Points     []string `json:"points"`
		MinBattery int      `json:"min_battery"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	err := h.orchestration.SaveMaintenanceSetup(engine.MaintenanceSetupInput{
		Points: req.Points, MinBattery: req.MinBattery,
	}, h.getUsername(r))
	var refusal *engine.MaintenanceSetupRefusal
	switch {
	case errors.As(err, &refusal):
		writeConfigJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "Not saved. Fix the marked fields.", "errors": refusal.Fields,
		})
	case err != nil:
		writeConfigJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
	default:
		writeConfigJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// apiRobotCallOver sends one robot to a move point and takes it out of
// service. No confirmation on the page (§11: nothing is deleted or lost); the
// refusal is CallRefusal's.
// POST /api/robots/maintenance/call-over {vehicle_id, point}
func (h *Handlers) apiRobotCallOver(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VehicleID string `json:"vehicle_id"`
		Point     string `json:"point"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.VehicleID == "" {
		h.jsonError(w, "vehicle_id is required", http.StatusBadRequest)
		return
	}
	if req.Point == "" {
		h.jsonError(w, "point is required", http.StatusBadRequest)
		return
	}
	if err := h.orchestration.CallOver(req.VehicleID, req.Point, h.getUsername(r)); err != nil {
		h.jsonError(w, err.Error(), http.StatusConflict)
		return
	}
	h.jsonSuccess(w)
}

// apiRobotMaintenanceRelease returns a robot to service, closing its open
// call.
// POST /api/robots/maintenance/release {vehicle_id}
func (h *Handlers) apiRobotMaintenanceRelease(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VehicleID string `json:"vehicle_id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.VehicleID == "" {
		h.jsonError(w, "vehicle_id is required", http.StatusBadRequest)
		return
	}
	if err := h.orchestration.ReleaseMaintenance(req.VehicleID, h.getUsername(r)); err != nil {
		h.jsonError(w, err.Error(), http.StatusConflict)
		return
	}
	h.jsonSuccess(w)
}
