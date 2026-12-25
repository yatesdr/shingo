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
	"shingocore/fleet/simulator"
	"shingocore/simrig"
)

// registerSimRoutes adds the dev-only sim control endpoints (the live speed
// toggle). Compiled only into -tags sim builds; the non-sim stub
// (sim_routes_stub.go) is a no-op, so production never exposes these.
func (h *Handlers) registerSimRoutes(r chi.Router) {
	r.Get("/sim/status", h.apiSimStatus)
	r.Post("/sim/speed", h.apiSimSetSpeed)

	// Fault injection for scripted scenarios (the cancel-mid-carry return
	// above all): read the fleet's deck/fault state, force a deck, fault a
	// robot, make cancels refuse, hand a robot to a person, stand it somewhere,
	// restart it, empty a pickup. All query-string driven so a curl one-liner
	// or a no-preflight browser POST can drive them.
	r.Get("/sim/robots", h.apiSimRobots)
	r.Post("/sim/robot/fault", h.apiSimRobotFault)
	r.Post("/sim/robot/deck", h.apiSimRobotDeck)
	r.Post("/sim/robot/hold", h.apiSimRobotHold)
	r.Post("/sim/robot/place", h.apiSimRobotPlace)
	r.Post("/sim/robot/restart", h.apiSimRobotRestart)
	r.Post("/sim/no-cart", h.apiSimNoCart)
	r.Post("/sim/cancel-fails", h.apiSimCancelFails)
	r.Post("/sim/create-fails", h.apiSimCreateFails)

	// The page rig (shingocore/simrig): fail one station's log page in its
	// own transaction. A JSON body, as the Edge's rigs take theirs.
	r.Get("/sim/rig/log-page", h.apiSimPageRigs)
	r.Post("/sim/rig/log-page", h.apiSimPageRigArm)
	r.Delete("/sim/rig/log-page", h.apiSimPageRigDisarm)
}

// simFleetControl is the slice of the simulator backend the injection routes
// drive. An interface rather than the concrete type so a test can hand the
// routes a fake; the engine's fleet backend satisfies it only in a sim build
// running the simulator, and the routes answer 503 otherwise.
type simFleetControl interface {
	SimRobots() ([]simulator.FleetRobot, error)
	SetRobotFault(id string, on bool) error
	SetRobotDeck(id string, loaded bool) error
	HoldRobot(id, by string) error
	PlaceRobot(id, at string, off float64) error
	RestartRobot(id string, off, blank time.Duration) error
	SetNoCart(at string, on bool) error
	SetCancelFails(on bool) error
	CancelFails() bool
	SetCreateFails(on bool) error
}

// simRobotJSON is one robot as a driver script reads it.
type simRobotJSON struct {
	ID         string `json:"id"`
	Busy       bool   `json:"busy"`
	At         string `json:"at"`
	DeckLoaded bool   `json:"deck_loaded"`
	Fault      bool   `json:"fault"`
	// HeldBy is the person at the controls, "" for the fleet. Connected and
	// Placed are false through a restart's two halves.
	HeldBy    string  `json:"held_by"`
	Connected bool    `json:"connected"`
	Placed    bool    `json:"placed"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
}

func toSimRobotJSON(r simulator.FleetRobot) simRobotJSON {
	return simRobotJSON{ID: r.ID, Busy: r.Busy, At: r.At, DeckLoaded: r.Loaded, Fault: r.Fault,
		HeldBy: r.HeldBy, Connected: r.Connected, Placed: r.Placed, X: r.X, Y: r.Y}
}

// simControl resolves the simulator behind the engine, writing the 503 itself
// when there is none.
func (h *Handlers) simControl(w http.ResponseWriter) (simFleetControl, bool) {
	sc, ok := h.engine.Fleet().(simFleetControl)
	if !ok {
		http.Error(w, "fleet backend is not the simulator", http.StatusServiceUnavailable)
		return nil, false
	}
	return sc, true
}

// simBoolParam reads a required boolean query parameter ("1"/"0", "true"/
// "false"), writing the 400 itself when it is missing or unreadable.
func simBoolParam(w http.ResponseWriter, r *http.Request, name string) (bool, bool) {
	v, err := strconv.ParseBool(r.URL.Query().Get(name))
	if err != nil {
		http.Error(w, name+" must be 1 or 0", http.StatusBadRequest)
		return false, false
	}
	return v, true
}

func writeSimJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// apiSimRobots reports every robot in the sim fleet plus the cancel-refusal
// toggle, so a driver script can wait on state (a deck going loaded is how it
// sees a pickup complete). Busy is as of the driver's last tick (one simulated
// second); deck, position and fault are live.
func (h *Handlers) apiSimRobots(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.simControl(w)
	if !ok {
		return
	}
	fleetRobots, err := sc.SimRobots()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	out := make([]simRobotJSON, 0, len(fleetRobots))
	for _, fr := range fleetRobots {
		out = append(out, toSimRobotJSON(fr))
	}
	writeSimJSON(w, map[string]any{"robots": out, "cancel_fails": sc.CancelFails()})
}

// apiSimRobotFault: POST /api/sim/robot/fault?id=AMR-03&on=1|0.
func (h *Handlers) apiSimRobotFault(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.simControl(w)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	on, ok := simBoolParam(w, r, "on")
	if !ok {
		return
	}
	if err := sc.SetRobotFault(id, on); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	log.Printf("[sim] api: robot %s fault set to %v", id, on)
	writeSimJSON(w, map[string]any{"ok": true, "id": id, "fault": on})
}

// apiSimRobotDeck: POST /api/sim/robot/deck?id=AMR-03&loaded=1|0.
func (h *Handlers) apiSimRobotDeck(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.simControl(w)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	loaded, ok := simBoolParam(w, r, "loaded")
	if !ok {
		return
	}
	if err := sc.SetRobotDeck(id, loaded); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	log.Printf("[sim] api: robot %s deck forced loaded=%v", id, loaded)
	writeSimJSON(w, map[string]any{"ok": true, "id": id, "deck_loaded": loaded})
}

// simNumberParam reads a numeric query parameter, fallback when it is absent,
// writing the 400 itself when it is unreadable.
func simNumberParam(w http.ResponseWriter, r *http.Request, name string, fallback float64) (float64, bool) {
	q := r.URL.Query().Get(name)
	if q == "" {
		return fallback, true
	}
	v, err := strconv.ParseFloat(q, 64)
	if err != nil {
		http.Error(w, name+" must be a number", http.StatusBadRequest)
		return 0, false
	}
	return v, true
}

// simAnswer writes an injection's outcome: 400 with the simulator's own words,
// or ok with what was set.
func simAnswer(w http.ResponseWriter, err error, set map[string]any) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	set["ok"] = true
	writeSimJSON(w, set)
}

// apiSimRobotHold: POST /api/sim/robot/hold?id=AMR-03&by=person-1 takes the
// robot's controls from the fleet; no by gives them back.
func (h *Handlers) apiSimRobotHold(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.simControl(w)
	if !ok {
		return
	}
	id, by := r.URL.Query().Get("id"), r.URL.Query().Get("by")
	simAnswer(w, sc.HoldRobot(id, by), map[string]any{"id": id, "held_by": by})
}

// apiSimRobotPlace: POST /api/sim/robot/place?id=AMR-03&at=SMN_031[&off=0.8]
// stands the robot at a point, or off metres beside it.
func (h *Handlers) apiSimRobotPlace(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.simControl(w)
	if !ok {
		return
	}
	id, at := r.URL.Query().Get("id"), r.URL.Query().Get("at")
	off, ok := simNumberParam(w, r, "off", 0)
	if !ok {
		return
	}
	simAnswer(w, sc.PlaceRobot(id, at, off), map[string]any{"id": id, "at": at, "off": off})
}

// The restart a plant's robots gave: about a minute silent, then 20 to 36
// seconds without a place.
const (
	simRestartOff   = 60.0
	simRestartBlank = 25.0
)

// apiSimRobotRestart: POST /api/sim/robot/restart?id=AMR-03[&off=60][&blank=25]
// restarts a robot; both are seconds on the sim clock.
func (h *Handlers) apiSimRobotRestart(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.simControl(w)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	off, ok := simNumberParam(w, r, "off", simRestartOff)
	if !ok {
		return
	}
	blank, ok := simNumberParam(w, r, "blank", simRestartBlank)
	if !ok {
		return
	}
	seconds := func(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }
	simAnswer(w, sc.RestartRobot(id, seconds(off), seconds(blank)), map[string]any{"id": id, "off": off, "blank": blank})
}

// apiSimNoCart: POST /api/sim/no-cart?at=SLN_004&on=1|0. While on, a robot sent
// to lift there finds nothing and its order fails at the fleet.
func (h *Handlers) apiSimNoCart(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.simControl(w)
	if !ok {
		return
	}
	on, ok := simBoolParam(w, r, "on")
	if !ok {
		return
	}
	at := r.URL.Query().Get("at")
	simAnswer(w, sc.SetNoCart(at, on), map[string]any{"at": at, "no_cart": on})
}

// apiSimCancelFails: POST /api/sim/cancel-fails?on=1|0. While on, every fleet
// cancel is refused and the order keeps running on its robot.
func (h *Handlers) apiSimCancelFails(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.simControl(w)
	if !ok {
		return
	}
	on, ok := simBoolParam(w, r, "on")
	if !ok {
		return
	}
	if err := sc.SetCancelFails(on); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	log.Printf("[sim] api: cancel-fails set to %v", on)
	writeSimJSON(w, map[string]any{"ok": true, "cancel_fails": on})
}

// apiSimCreateFails turns fleet create refusals on or off (the fleet-refusal
// scenario: a refused create parks the order under fleet_unavailable).
func (h *Handlers) apiSimCreateFails(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.simControl(w)
	if !ok {
		return
	}
	on, ok := simBoolParam(w, r, "on")
	if !ok {
		return
	}
	if err := sc.SetCreateFails(on); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	log.Printf("[sim] api: create-fails set to %v", on)
	writeSimJSON(w, map[string]any{"ok": true, "create_fails": on})
}

// apiSimStatus reports the current sim-clock speed + simulated time so the dev
// top-strip can render the live state.
func (h *Handlers) apiSimStatus(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{"sim": true, "has_clock": false}
	if sc := clock.AsSimClock(); sc != nil {
		resp["has_clock"] = true
		resp["speed"] = sc.Speed()                    // EFFECTIVE rate the clock actually runs
		resp["requested_speed"] = sc.RequestedSpeed() // what was asked (may exceed speed when capped)
		resp["max_speed"] = sc.MaxSpeed()             // the effective-speed cap
		resp["sim_now"] = sc.Now().UTC().Format(time.RFC3339)
		resp["epoch"] = sc.Epoch().UTC().Format(time.RFC3339)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// apiSimSetSpeed changes the sim speed multiplier live via SimClock.SetSpeed.
// The re-pacing tickers (PLC counters, fleet driver) pick up the new rate on
// their next cycle, so production + transit speed change without a restart.
func (h *Handlers) apiSimSetSpeed(w http.ResponseWriter, r *http.Request) {
	// Accept ?speed=N (a no-body POST is a CORS "simple request", so the dev
	// top-strip can set the edge's speed cross-origin without a preflight) or a
	// JSON body {"speed": N}.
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
	// Return the EFFECTIVE speed (post-cap) plus the request + cap so the dev
	// top-strip can show "asked N×, running M×" when a crank was clamped.
	json.NewEncoder(w).Encode(map[string]any{
		"ok":              true,
		"speed":           sc.Speed(),
		"requested_speed": sc.RequestedSpeed(),
		"max_speed":       sc.MaxSpeed(),
	})
}

// apiSimPageRigs lists the page rigs armed since the last disarm.
func (h *Handlers) apiSimPageRigs(w http.ResponseWriter, r *http.Request) {
	writeSimJSON(w, map[string]any{"rigs": simrig.Pages.Status()})
}

// apiSimPageRigArm arms a page rig from a simrig.PageSpec body ({station,
// nth|first, count}); one it could not fire as named is a 400.
func (h *Handlers) apiSimPageRigArm(w http.ResponseWriter, r *http.Request) {
	var spec simrig.PageSpec
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		http.Error(w, "want {station, nth or first, count}: "+err.Error(), http.StatusBadRequest)
		return
	}
	st, err := simrig.Pages.Arm(spec)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeSimJSON(w, st)
}

// apiSimPageRigDisarm disarms every page rig and lists them as they stood;
// the rig logs each that did not fire as often as armed.
func (h *Handlers) apiSimPageRigDisarm(w http.ResponseWriter, r *http.Request) {
	writeSimJSON(w, map[string]any{"rigs": simrig.Pages.Disarm()})
}
