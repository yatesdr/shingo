package www

import (
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"shingo/protocol/clock"

	"shingocore/dispatch"
	"shingocore/fleet"
)

func (h *Handlers) handleRobots(w http.ResponseWriter, r *http.Request) {
	robots := h.engine.GetAllCachedRobots()
	data := map[string]any{
		"Page":   "robots",
		"Robots": robots,
		// The order each robot is on, so a tile names it. Keyed by vehicle id;
		// the template looks its own robot up.
		"OrderLines": robotOrderLines(h.engine.OrderService(), h.engine.AppConfig()),
	}
	h.render(w, r, "robots.html", data)
}

func (h *Handlers) apiRobotsStatus(w http.ResponseWriter, r *http.Request) {
	h.jsonOK(w, h.engine.GetAllCachedRobots())
}

func (h *Handlers) apiRobotSetAvailability(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VehicleID string `json:"vehicle_id"`
		Available bool   `json:"available"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	rl, ok := h.engine.Fleet().(fleet.RobotLister)
	if !ok {
		h.jsonError(w, "fleet backend does not support robot management", http.StatusNotImplemented)
		return
	}
	if err := rl.SetAvailability(req.VehicleID, req.Available); err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

func (h *Handlers) apiRobotRetryFailed(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VehicleID string `json:"vehicle_id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	rl, ok := h.engine.Fleet().(fleet.RobotLister)
	if !ok {
		h.jsonError(w, "fleet backend does not support robot management", http.StatusNotImplemented)
		return
	}
	if err := rl.RetryFailed(req.VehicleID); err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiRobotForceComplete ends a robot's task at the fleet. REFUSED while the
// robot is on a Shingo order: Core reads a forced finish exactly as a real one
// (rds.StateFinished maps to delivered), so it would record the bin at the
// destination whether or not it moved. That order is ended from the order
// itself (Cancel Order), which cancels it through Core. Parking and charging
// orders are the fleet's own and carry no bin, which is what this is for.
func (h *Handlers) apiRobotForceComplete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VehicleID string `json:"vehicle_id"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if line := robotOrderLines(h.engine.OrderService(), h.engine.AppConfig())[req.VehicleID]; line.OrderID != 0 {
		h.jsonError(w, fmt.Sprintf("%s is on order #%d: force complete would record it delivered whether or not the bin moved. Cancel the order instead.",
			req.VehicleID, line.OrderID), http.StatusConflict)
		return
	}
	rl, ok := h.engine.Fleet().(fleet.RobotLister)
	if !ok {
		h.jsonError(w, "fleet backend does not support robot management", http.StatusNotImplemented)
		return
	}
	if err := rl.ForceComplete(req.VehicleID); err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiRobotControl takes or releases the fleet manager's control lock on a
// robot. A robot whose lock someone else holds (a handheld, RoboShop) stays
// undispatchable however often it is set dispatchable; releasing control is
// what returns such a robot to work.
func (h *Handlers) apiRobotControl(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VehicleID string `json:"vehicle_id"`
		Take      bool   `json:"take"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.VehicleID == "" {
		h.jsonError(w, "vehicle_id is required", http.StatusBadRequest)
		return
	}
	vc, ok := h.engine.Fleet().(fleet.VendorCommander)
	if !ok {
		h.jsonError(w, "fleet backend does not support robot control", http.StatusNotImplemented)
		return
	}
	cmd := "release"
	if req.Take {
		cmd = "preempt"
	}
	if _, err := vc.ExecuteVendorCommand(fleet.VendorCommand{Type: cmd, RobotID: req.VehicleID}); err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonSuccess(w)
}

// apiRobotMoveTo sends a robot to a location: no bin is picked up, nothing is
// delivered, and no order is created. It is a fleet command, closed by the
// fleet on arrival (Complete: true).
// PIN: TestRobotMove_MakesNoOrder
// PIN: TestRobotMove_AnOccupiedDestinationIsNotAnObstacle
func (h *Handlers) apiRobotMoveTo(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeliveryNode string `json:"delivery_node"`
		Priority     int    `json:"priority"`
	}
	if !h.parseJSON(w, r, &req) {
		return
	}
	if req.DeliveryNode == "" {
		h.jsonError(w, "destination node is required", http.StatusBadRequest)
		return
	}
	destNode := h.resolveDropoff(w, req.DeliveryNode)
	if destNode == nil {
		return
	}

	// Lanes are off-limits to this door, statically. Every other lane entry goes
	// through admission, which can say "not yet" because an order parks and a
	// releaser wakes it; this command has neither, and an unrecorded robot in a
	// corridor is invisible to the next order's occupancy read. A bin move, or
	// the vendor's console for maintenance, is the way into a lane.
	lane, err := h.engine.Dispatcher().LaneForNode(destNode.ID)
	if err != nil {
		h.jsonError(w, "could not tell whether "+destNode.Name+" is in a lane: "+err.Error(),
			http.StatusInternalServerError)
		return
	}
	if lane != nil {
		h.jsonError(w, "manual robot moves cannot target lane slots ("+destNode.Name+" is in lane "+
			lane.Name+"); use a bin move, or the fleet console for maintenance",
			http.StatusBadRequest)
		return
	}

	// No occupancy gate: this command places no bin, so a bin at the node is
	// scenery, and sending a robot to look at something there is the use.
	// PreviewDropoffCapacity guards the real order doors.
	// PIN: TestApiRobotMoveTo_DoesNotConsultDropoffCapacity

	// No order row, so no ExternalID: the vendor id is this command's only
	// handle, which is why it carries a whole uuid.
	vendorOrderID := dispatch.VendorIDPrefix + "move-" + uuid.New().String()
	if _, err := h.engine.Fleet().CreateOrder(fleet.CreateOrderRequest{
		OrderID: vendorOrderID,
		Blocks: []fleet.OrderBlock{
			{BlockID: vendorOrderID + "-b1", Location: destNode.Name},
		},
		Priority: req.Priority,
		// The fleet closes this order when the robot arrives; false would leave
		// one open at the vendor for every send-to.
		Complete: true,
	}); err != nil {
		h.jsonError(w, "fleet did not accept the move: "+err.Error(), http.StatusInternalServerError)
		return
	}

	h.jsonOK(w, map[string]any{
		"vendor_order_id": vendorOrderID,
		"destination":     destNode.Name,
	})
}

// ── The localization board ─────────────────────────────────────────────────

// boardWindows are the preset windows the page may ask for: an allow-list,
// because a window is offerable only if the record can answer it, and these
// sum from daily histograms. There is no "24h": the roll-up closes complete
// days only, so a one-day window ending now asks for the day that does not
// exist yet; the date-range params ask for a short span.
var boardWindows = map[string]int{
	"7d":  7,
	"30d": 30,
}

// boardMaxSpanDays bounds a from/to range: the windowed read is a grouped query
// over lanes x days, so a year is a real answer and an unbounded one is a scan.
const boardMaxSpanDays = 366

// apiLocalizationBoard serves the robots page's map overlay: state only, since
// the page draws geometry from /api/map/edges.
//
// ?window= is a preset (7d, 30d) ending today; ?from=&to= names a day range,
// inclusive on the wire (the roll-up's exclusive day boundary is this
// handler's business). Both is a 400, not a precedence rule the caller cannot
// see. ?robot= filters to one vehicle; empty is the fleet; an unknown vehicle
// is a 400, not a silent fall-through to the fleet's answer.
func (h *Handlers) apiLocalizationBoard(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	label := q.Get("window")
	fromStr, toStr := q.Get("from"), q.Get("to")

	var days int
	var to time.Time
	// The server's clock, not the wall's: the page resolves its range from
	// serverNow(), and the two only differ where one of them is wrong.
	now := clock.Now()
	switch {
	case label != "" && (fromStr != "" || toStr != ""):
		h.jsonError(w, "window and from/to are mutually exclusive; send one or the other",
			http.StatusBadRequest)
		return
	case label != "":
		var ok bool
		days, ok = boardWindows[label]
		if !ok {
			// A window this cannot serve is a 400, never a silent fallback to one
			// it can. Quietly answering a different question than the one asked is
			// how a reader compares last week's numbers against this week's label.
			h.jsonError(w, fmt.Sprintf("window: %q is not one of 7d, 30d", label),
				http.StatusBadRequest)
			return
		}
		to = now
	case fromStr != "" || toStr != "":
		if fromStr == "" || toStr == "" {
			// A half-range is not the default window wearing a date — it is a
			// caller who thinks they asked for a range and would read whatever
			// came back as their range's answer.
			h.jsonError(w, "from and to must be sent together",
				http.StatusBadRequest)
			return
		}
		from, err := time.ParseInLocation("2006-01-02", fromStr, time.UTC)
		if err != nil {
			h.jsonError(w, fmt.Sprintf("from: %q is not a YYYY-MM-DD date", fromStr),
				http.StatusBadRequest)
			return
		}
		toIncl, err := time.ParseInLocation("2006-01-02", toStr, time.UTC)
		if err != nil {
			h.jsonError(w, fmt.Sprintf("to: %q is not a YYYY-MM-DD date", toStr),
				http.StatusBadRequest)
			return
		}
		if from.After(toIncl) {
			h.jsonError(w, fmt.Sprintf("from %s is after to %s", fromStr, toStr),
				http.StatusBadRequest)
			return
		}
		// days and to in the board's own convention: to is the inclusive last
		// day (LocalizationBoardAt applies the exclusive +1 itself), and days
		// is the inclusive span — Aug 1 to Aug 13 is 13 days, not 12.
		to = toIncl
		days = int(toIncl.Sub(from).Hours()/24) + 1
		if days > boardMaxSpanDays {
			h.jsonError(w, fmt.Sprintf("range %s to %s is %d days; the maximum is %d",
				fromStr, toStr, days, boardMaxSpanDays), http.StatusBadRequest)
			return
		}
		// "Today" is the plant's: the page sends the plant date, and a plant
		// east of UTC is a day ahead of UTC for part of every day.
		py, pm, pd := now.In(plantLocation).Date()
		if toIncl.After(time.Date(py, pm, pd, 0, 0, 0, 0, time.UTC)) {
			// A to in the future would silently serve a shorter answer than
			// the label claims — the window-label failure again, from the
			// other side. today is allowed: it is a legitimate inclusive end
			// that simply has no rolled-up rows yet, and data_days says so.
			h.jsonError(w, fmt.Sprintf("to %s is in the future", toStr),
				http.StatusBadRequest)
			return
		}
		label = fromStr + " → " + toStr
	default:
		label, days = "7d", boardWindows["7d"]
		to = now
	}

	robot := q.Get("robot")
	if robot != "" {
		known := false
		for _, rb := range h.engine.GetAllCachedRobots() {
			if rb.VehicleID == robot {
				known = true
				break
			}
		}
		if !known {
			h.jsonError(w, fmt.Sprintf("robot: %q is not a known vehicle", robot),
				http.StatusBadRequest)
			return
		}
	}
	board, err := h.engine.NodeService().LocalizationBoardAt(label, days, to, robot)
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.jsonOK(w, board)
}

// apiLaneChange serves the change annotation for one lane's most recent edit.
//
// Its own endpoint rather than a field on the board payload: most lanes have
// never been edited, so folding it in would compute a before/after for every
// lane to answer a question about the one the reader clicked.
func (h *Handlers) apiLaneChange(w http.ResponseWriter, r *http.Request) {
	area := r.URL.Query().Get("area")
	lane := r.URL.Query().Get("lane")
	if area == "" || lane == "" {
		h.jsonError(w, "area and lane are required", http.StatusBadRequest)
		return
	}
	ch, ok, err := h.engine.NodeService().LaneChangeAt(area, lane, time.Now())
	if err != nil {
		h.jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		// Never edited is not an error and not an empty annotation — it is a
		// different answer, and the page renders it as one.
		h.jsonOK(w, map[string]any{"changed": false})
		return
	}
	h.jsonOK(w, map[string]any{"changed": true, "annotation": ch})
}
