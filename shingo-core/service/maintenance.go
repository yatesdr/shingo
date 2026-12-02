package service

import (
	"sort"
	"time"

	"shingocore/store/maintenance"
)

// The Robots page's Maintenance tab, read side.
//
// ASSEMBLED HERE, NOT IN THE HANDLER, for the localization board's reason: www
// may not import a store sub-package, so the types below are this package's
// and the handler never names store/maintenance. Whether a robot can be called
// over right now is NOT here: that answer reads the fleet and the dispatch
// seam, so it is engine.CallRefusal, which the handler asks per robot with the
// same words the call-over verb refuses with.

// MaintenanceSetupView is the plant's call-over pick list as saved. Points is
// empty when none is saved, which means nothing can be called over.
type MaintenanceSetupView struct {
	Saved      bool       `json:"saved"`
	Points     []string   `json:"points"`
	MinBattery int        `json:"min_battery"`
	UpdatedAt  *time.Time `json:"updated_at"`
}

// MaintenanceCallView is one call-over: a person sent a robot to a move point
// and it stays out of service until released.
type MaintenanceCallView struct {
	VehicleID     string     `json:"vehicle_id"`
	Point         string     `json:"point"`
	VendorOrderID string     `json:"vendor_order_id"`
	CalledBy      string     `json:"called_by"`
	CalledAt      time.Time  `json:"called_at"`
	ReleasedBy    string     `json:"released_by"`
	ReleasedAt    *time.Time `json:"released_at"`
}

// MaintenanceRecord is the Maintenance tab's payload from the database: the
// setup, the robots out of service, and the call history since Since.
type MaintenanceRecord struct {
	Setup  MaintenanceSetupView   `json:"setup"`
	Open   []MaintenanceCallView  `json:"open"`
	Calls  []MaintenanceCallView  `json:"calls"`
	Since  time.Time              `json:"since"`
}

// maintenanceHistoryDays is how far back the tab lists calls: the trial's
// window, inside the record's 90-day retention.
const maintenanceHistoryDays = 60

// maintenanceHistoryLimit caps the list; the cap keeps a mistake from
// rendering thousands.
const maintenanceHistoryLimit = 500

// MaintenanceRecordAt reads the Maintenance tab's record as of now, counting
// "today" from midnight in loc (the plant's day). Three queries: the setup
// row, the open calls, and the history.
func (s *NodeService) MaintenanceRecordAt(loc *time.Location, now time.Time) (MaintenanceRecord, error) {
	if loc == nil {
		loc = time.UTC
	}
	var out MaintenanceRecord
	setup, ok, err := s.db.MaintenanceSetup()
	if err != nil {
		return out, err
	}
	out.Setup = maintenanceSetupView(setup, ok)

	open, err := s.db.MaintenanceOpenCalls()
	if err != nil {
		return out, err
	}
	out.Open = callViews(open)

	local := now.In(loc)
	out.Since = time.Date(local.Year(), local.Month(), local.Day()-maintenanceHistoryDays, 0, 0, 0, 0, loc)
	calls, err := s.db.MaintenanceCalls(out.Since, maintenanceHistoryLimit)
	if err != nil {
		return out, err
	}
	out.Calls = callViews(calls)
	return out, nil
}

// MaintenanceSetupNow is the saved setup alone, for a caller that needs no
// history. One query.
func (s *NodeService) MaintenanceSetupNow() (MaintenanceSetupView, error) {
	setup, ok, err := s.db.MaintenanceSetup()
	if err != nil {
		return MaintenanceSetupView{}, err
	}
	return maintenanceSetupView(setup, ok), nil
}

func maintenanceSetupView(setup maintenance.Setup, ok bool) MaintenanceSetupView {
	v := MaintenanceSetupView{Saved: ok, Points: []string{}}
	if !ok {
		return v
	}
	v.Points = setup.Points
	v.MinBattery = setup.MinBattery
	at := setup.UpdatedAt
	v.UpdatedAt = &at
	return v
}

// callViews maps the store's calls to the wire, newest to oldest kept as they
// arrived.
func callViews(calls []maintenance.Call) []MaintenanceCallView {
	out := make([]MaintenanceCallView, 0, len(calls))
	for _, c := range calls {
		out = append(out, MaintenanceCallView{
			VehicleID: c.VehicleID, Point: c.Point, VendorOrderID: c.VendorOrderID,
			CalledBy: c.CalledBy, CalledAt: c.CalledAt,
			ReleasedBy: c.ReleasedBy, ReleasedAt: c.ReleasedAt,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CalledAt.After(out[j].CalledAt) })
	return out
}

// InMaintenanceNow reports whether a robot is out of service. One query, for
// callers that need the one answer (the call-over's refusal).
func (s *NodeService) InMaintenanceNow(vehicleID string) (bool, error) {
	return maintenance.InMaintenance(s.db.DB, vehicleID)
}

// MaintenanceKioskKeyNow is the setup's kiosk key, "" when none is set. It is
// the wall page's write credential: the signed-in page reads it to build the
// Kiosk link, and the two write doors compare against it when a request
// carries no session. It never rides the tab's public read.
func (s *NodeService) MaintenanceKioskKeyNow() (string, error) {
	setup, _, err := s.db.MaintenanceSetup()
	if err != nil {
		return "", err
	}
	return setup.KioskKey, nil
}

// SetMaintenanceKioskKey writes a new kiosk key and audits the rotation. The
// key is 32 hex characters of crypto/rand; the caller stores what it is given,
// so tests can pin the round trip.
func (s *NodeService) SetMaintenanceKioskKey(key, actor string) error {
	if err := s.db.SetMaintenanceKioskKey(key); err != nil {
		return err
	}
	// Entity id 0 is the fire-alarm shape for a string-keyed entity; the key
	// itself is the value and is not echoed.
	return s.db.AppendAudit("maintenance", 0, "kiosk_key", "", "rotated", actor)
}
