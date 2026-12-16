package engine

// maintenance.go — the maintenance call-over.
//
// A plant sets up its move points on the Robots page's Maintenance tab (scene
// APs and a battery floor). A person picks a robot and a move point and calls
// it over: one pinned vendor order moves the robot to the point, out of
// service until released, with WHO/WHICH/WHERE audited. No clock: the
// air-knife loop died with v195, and a call-over is a person's act.
//
// A CALL-OVER ORDER IS NOT A CORE ORDER: its only record is its
// maintenance_calls row (R2-5).

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/service"
	"shingocore/store/maintenance"
)

// dispatchMaintenance sends vehicle to point as one pinned vendor order and
// returns its id; CallOver records the call.
//
// THE INVARIANT (R2-5, as the cleaning order's): this writes no orders row and
// never calls the tracker. No bin task on any block: the robot drives to the
// point and stays there until released.
//
// If the fleet refuses the order nothing is recorded: there is no call to
// release, and a row for it would read as a robot in maintenance that is not.
func (e *Engine) dispatchMaintenance(vehicle, point string) (string, error) {
	orderID := dispatch.VendorIDPrefix + "maint-" + uuid.New().String()
	if _, err := e.fleet.CreateOrder(fleet.CreateOrderRequest{
		OrderID: orderID,
		Vehicle: vehicle,
		Blocks: []fleet.OrderBlock{
			{BlockID: orderID + "-b1", Location: point},
		},
		// Complete:false: the order never finishes - the robot drives to the
		// point and HOLDS there, its open order its out-of-service state.
		Complete: false,
	}); err != nil {
		return "", fmt.Errorf("fleet did not accept the order: %w", err)
	}
	return orderID, nil
}

// CallRefusal is why robot r may not be called over now, in words for the
// Maintenance tab, "" when it may: the POST and the page's disabled button
// read this one function; inMaintenance is the record's answer, not the
// fleet's.
//
// OFF DISPATCH or IN ERROR is refused (the cleaning rule kept): a pinned
// order for either waits at the vendor and Release completes the order, so
// the robot would drive to the spot after it went back to work. Recover
// first, then call over. Working is refused (yanking strands the task), as
// is maybe carrying a bin: a bin stranded at an AP is what this prevents.
func CallRefusal(r fleet.RobotStatus, inMaintenance bool, minBattery int) string {
	switch {
	case !r.Connected:
		return "not connected"
	case !r.Available:
		return "not dispatchable"
	case r.Emergency:
		return "emergency stop"
	case r.IsError:
		return "in error"
	case r.Blocked:
		return "blocked"
	case r.Busy:
		return "on a task"
	}
	if carrying, sure := service.RobotCarryingBin(r); carrying || !sure {
		return "may be carrying a bin"
	}
	switch {
	case r.RelocStatus == 0 || r.RelocStatus == 2:
		return "not localized"
	case r.BatteryLevel < float64(minBattery):
		return fmt.Sprintf("battery %.0f%% is below %d%%", r.BatteryLevel, minBattery)
	case inMaintenance:
		return "already in maintenance"
	}
	return ""
}

// MaintenancePointLookup is what MaintenancePointProblems reads of the scene
// and of Core's nodes; *service.NodeService satisfies it, so the engine and
// the Maintenance tab ask the same questions of the same doors.
type MaintenancePointLookup interface {
	ClassOfPoint(instanceName string) (string, error)
	GetByName(name string) (*domain.Node, error)
}

// LaneLookup is the lane half; *dispatch.Dispatcher satisfies it.
type LaneLookup interface {
	LaneForNode(nodeID int64) (*domain.Node, error)
}

// MaintenancePointProblems checks move points, keyed "points.<i>" (0-based) so
// the setup block draws each under its own row. nil when every point is fine;
// empty points is not a problem (it is "no points saved").
//
// A point must be in the scene: the fleet terminates an order whose block
// names a point it does not have. A point that is a Core node inside a lane is
// refused: Core's lane census counts reservations, and a robot driving a lane
// on a vendor-only order is invisible to it. A lookup that fails is a problem
// too: a check that cannot say "fine" must not say it.
func MaintenancePointProblems(points []string, pts MaintenancePointLookup, lanes LaneLookup) map[string]string {
	var out map[string]string
	bad := func(i int, msg string) {
		if out == nil {
			out = map[string]string{}
		}
		out[fmt.Sprintf("points.%d", i)] = msg
	}
	for i, p := range points {
		class, err := pts.ClassOfPoint(p)
		if err != nil {
			bad(i, fmt.Sprintf("%s could not be checked against the scene: %v", p, err))
			continue
		}
		if class == "" {
			bad(i, p+" is not in the scene")
			continue
		}
		n, err := pts.GetByName(p)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && n == nil) {
			continue // not a Core node: nothing of Core's to collide with
		}
		if err != nil {
			bad(i, fmt.Sprintf("%s could not be checked against Core's nodes: %v", p, err))
			continue
		}
		lane, err := lanes.LaneForNode(n.ID)
		if err != nil {
			bad(i, fmt.Sprintf("%s could not be checked for a lane: %v", p, err))
			continue
		}
		if lane != nil {
			bad(i, fmt.Sprintf("%s is in lane %s", p, lane.Name))
		}
	}
	return out
}

// MaintenanceSetupRefusal is a setup the server would not save, field by
// field, keyed the way the settings page draws errors ("min_battery",
// "points.<i>").
type MaintenanceSetupRefusal struct {
	Fields map[string]string
}

func (r *MaintenanceSetupRefusal) Error() string {
	keys := make([]string, 0, len(r.Fields))
	for k := range r.Fields {
		keys = append(keys, k)
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+r.Fields[k])
	}
	return "maintenance setup refused: " + strings.Join(parts, "; ")
}

// MaintenanceSetupInput is a setup as the Maintenance tab sends it.
// Engine-owned rather than the store's type because www may not import the
// store.
type MaintenanceSetupInput struct {
	Points     []string
	MinBattery int
}

// SaveMaintenanceSetup validates and stores the plant's call-over pick list,
// and audits the change. Points are trimmed and blanks dropped before they are
// numbered for errors; an empty list is a valid save and means nothing can be
// called over until points are saved.
func (e *Engine) SaveMaintenanceSetup(in MaintenanceSetupInput, actor string) error {
	s := maintenance.Setup{Points: []string{}, MinBattery: in.MinBattery}
	for _, p := range in.Points {
		if p = strings.TrimSpace(p); p != "" {
			s.Points = append(s.Points, p)
		}
	}
	fields := map[string]string{}
	if s.MinBattery < 0 || s.MinBattery > 100 {
		fields["min_battery"] = "A percent, 0 to 100."
	}
	for k, v := range MaintenancePointProblems(s.Points, e.nodeService, e.dispatcher) {
		fields[k] = v
	}
	if len(fields) > 0 {
		return &MaintenanceSetupRefusal{Fields: fields}
	}
	old, hadOld, err := maintenance.GetSetup(e.db.DB)
	if err != nil {
		return err
	}
	if err := maintenance.SaveSetup(e.db.DB, s); err != nil {
		return err
	}
	oldText := ""
	if hadOld {
		oldText = maintenanceSetupText(old)
	}
	if err := e.auditService.Append("maintenance", 0, "setup", oldText, maintenanceSetupText(s), actor); err != nil {
		e.dbg("maintenance: audit setup: %v", err)
	}
	return nil
}

// maintenanceSetupText is the audit row's rendering of a setup.
func maintenanceSetupText(s maintenance.Setup) string {
	return fmt.Sprintf("points=%s min_battery=%d%%", strings.Join(s.Points, ","), s.MinBattery)
}

// CallOver sends vehicleID to point and takes it out of service until
// released. The move is the act: the pinned vendor order goes first, the call
// is recorded the moment the fleet accepts it, and the out-of-service flag
// lands last — an undispatchable robot is one the fleet will not dispatch, and
// the move IS a dispatch, so the flag must not precede the order. Audited.
func (e *Engine) CallOver(vehicleID, point, actor string) error {
	setup, ok, err := maintenance.GetSetup(e.db.DB)
	if err != nil {
		return err
	}
	if !ok || len(setup.Points) == 0 {
		return errors.New("no move points are set up")
	}
	known := false
	for _, p := range setup.Points {
		if p == point {
			known = true
			break
		}
	}
	if !known {
		return fmt.Errorf("%s is not a saved move point", point)
	}
	if problems := MaintenancePointProblems([]string{point}, e.nodeService, e.dispatcher); len(problems) > 0 {
		return errors.New(firstPointProblem(problems))
	}
	robots, _ := e.latestPolledRobots()
	var robot *fleet.RobotStatus
	for i := range robots {
		if robots[i].VehicleID == vehicleID {
			robot = &robots[i]
			break
		}
	}
	inMaintenance, err := maintenance.InMaintenance(e.db.DB, vehicleID)
	if err != nil {
		return err
	}
	if robot == nil {
		return errors.New("not in the fleet's latest report")
	}
	if why := CallRefusal(*robot, inMaintenance, setup.MinBattery); why != "" {
		return errors.New(why)
	}
	// Retention: the prune is the once-a-day statement, and a call-over is the
	// only writer left.
	if _, err := maintenance.PruneCalls(e.db.DB, time.Now()); err != nil {
		e.dbg("maintenance: prune: %v", err)
	}

	// The open call is checked BEFORE anything is sent: two people calling the
	// same robot at once must not leave the second's order at the vendor.
	if inMaintenance {
		return errors.New("already in maintenance")
	}

	orderID, err := e.dispatchMaintenance(vehicleID, point)
	if err != nil {
		return err
	}
	_, recorded, err := maintenance.RecordCall(e.db.DB, vehicleID, point, orderID, actor, time.Now())
	if err != nil || !recorded {
		// The order is at the vendor with no record: cancel what we can and
		// say so - a robot holding at its point with no call row is out of
		// service with nobody holding the key.
		if cerr := e.fleet.CancelOrder(orderID); cerr != nil {
			e.logFn("maintenance: %s sent to %s but could not be recorded, and the cancel was refused: %v (%v)",
				vehicleID, point, err, cerr)
		}
		if err != nil {
			return fmt.Errorf("the fleet accepted the move but it could not be recorded: %w", err)
		}
		return errors.New("already in maintenance")
	}
	if err := e.auditService.Append("maintenance", 0, "call_over", "", vehicleID+" to "+point, actor); err != nil {
		e.dbg("maintenance: audit call_over %s: %v", vehicleID, err)
	}
	e.logFn("maintenance: %s called over to %s by %s (%s)", vehicleID, point, actor, orderID)
	return nil
}

// ReleaseMaintenance returns a robot to service, closing its open call.
// Audited. The open call is read FIRST and the fleet is touched only once the
// robot was in maintenance: releasing a robot that was never called over must
// not flip anything at the vendor. The open order completes (ReleaseOrder's
// complete), which is what returns the robot to work - there is no
// dispatch-flag switching in this feature at all.
//
// The call closes only when the release completed the order or, the release
// failing, the fleet says the order is over (fleetSaysOrderOver). Otherwise
// it refuses with the fleet's words and the call stays open for a retry.
// PIN: TestReleaseMaintenance_TheCallClosesOnlyWhenTheOrderIsOver
func (e *Engine) ReleaseMaintenance(vehicleID, actor string) error {
	open, err := maintenance.InMaintenance(e.db.DB, vehicleID)
	if err != nil {
		return err
	}
	if !open {
		return errors.New("not in maintenance")
	}
	call, err := e.openCallFor(vehicleID)
	if err != nil {
		return err
	}
	if call != nil && call.VendorOrderID != "" {
		if err := e.fleet.ReleaseOrder(call.VendorOrderID, nil, true); err != nil {
			over, why := e.fleetSaysOrderOver(call.VendorOrderID)
			if !over {
				e.logFn("maintenance: %s not released: %v (%s)", vehicleID, err, why)
				return fmt.Errorf("the fleet refused the return to service: %w", err)
			}
			e.logFn("maintenance: %s released: the release failed (%v), but %s; closing the call", vehicleID, err, why)
		}
	}
	closed, err := maintenance.Release(e.db.DB, vehicleID, actor, time.Now())
	if err != nil {
		return err
	}
	if !closed {
		return errors.New("not in maintenance")
	}
	if err := e.auditService.Append("maintenance", 0, "release", vehicleID+" to service", "", actor); err != nil {
		e.dbg("maintenance: audit release %s: %v", vehicleID, err)
	}
	e.logFn("maintenance: %s released by %s", vehicleID, actor)
	return nil
}

// fleetSaysOrderOver asks the fleet whether the order is over, after a release
// of it failed, and says why in words for the log. Over is a positive answer
// only: a terminal state or no such order from a fleet that reads one order
// (fleet.VendorCommander), or a mission the in-process fleet does not hold
// (fleet.MissionRegistry). A read that fails, or a fleet that can be asked
// neither way, is not over.
func (e *Engine) fleetSaysOrderOver(vendorOrderID string) (bool, string) {
	if vc, ok := e.fleet.(fleet.VendorCommander); ok {
		d, err := vc.GetVendorOrderDetail(vendorOrderID)
		switch {
		case errors.Is(err, fleet.ErrNoSuchOrder):
			return true, "the fleet holds no such order"
		case err != nil:
			return false, "the order's state could not be read: " + err.Error()
		case d == nil:
			return false, "the fleet's read named no state"
		case d.IsTerminal:
			return true, "the fleet says the order is " + d.State
		}
		return false, "the fleet says the order is " + d.State
	}
	if reg, ok := e.fleet.(fleet.MissionRegistry); ok {
		if !reg.HasOrder(vendorOrderID) {
			return true, "the fleet holds no such mission"
		}
		return false, "the fleet still holds the mission"
	}
	return false, "the fleet cannot be asked about one order"
}

// openCallFor reads the robot's open call, for the release's fleet step.
func (e *Engine) openCallFor(vehicleID string) (*maintenance.Call, error) {
	open, err := maintenance.OpenCalls(e.db.DB)
	if err != nil {
		return nil, err
	}
	for i := range open {
		if open[i].VehicleID == vehicleID {
			return &open[i], nil
		}
	}
	return nil, nil
}

// firstPointProblem is the problem on the lowest-numbered point, so the words
// are the same on every read.
func firstPointProblem(p map[string]string) string {
	best, bestI := "", -1
	for k, msg := range p {
		var i int
		if _, err := fmt.Sscanf(k, "points.%d", &i); err != nil {
			i = 1 << 30
		}
		if bestI < 0 || i < bestI || (i == bestI && msg < best) {
			best, bestI = msg, i
		}
	}
	return best
}
