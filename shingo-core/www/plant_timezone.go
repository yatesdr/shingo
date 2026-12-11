package www

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"

	"shingo/shared/planttime"
)

// An unconfigured Core resolves to planttime.DefaultZone, UTC (the resolution
// is planttime.ResolveZone), because visibly wrong beats plausibly right: an
// unset zone shows as an obviously foreign clock, not a subtly shifted local
// one, and Edges report their zone to /edges, where blank is a warn badge.
//
// Deploy order, per plant: set `timezone:` in the site's shingocore.yaml before
// a Core with this default reaches it. A plant relying on an old default lands
// on UTC in the labels and in the bare YYYY-MM-DD filters, so "Today" would
// start the previous evening.

// plantLocation is the plant's IANA timezone, resolved once from the
// PLANT_TIMEZONE env var (default UTC, planttime.DefaultZone), then from the
// yaml `timezone:` at router construction. Timestamps are stored UTC, but bare
// YYYY-MM-DD date filters resolve in this zone, so "Today" is the plant's day,
// not the UTC server's. Display is plant-local for every viewer
// (shared/planttime), and this var is Core's one resolution point: date
// filters, day truncation and the formatTime template helper read it.
var plantLocation = loadPlantLocation()

func loadPlantLocation() *time.Location {
	z := planttime.ResolveZone("")
	if z.Invalid != "" {
		log.Printf("www: PLANT_TIMEZONE %q invalid; falling back to UTC", z.Invalid)
	}
	return z.Loc
}

// applyPlantTimezoneConfig folds the yaml `timezone:` field in at router
// construction, before any request is served. Precedence: PLANT_TIMEZONE
// env (applied at package init — kept working so existing deployments
// don't move on upgrade), then the config field, then the default. The log
// names the SOURCE so a wrong zone is diagnosable from the journal —
// "which knob made this clock" is the first question at a plant.
func applyPlantTimezoneConfig(cfgTimezone string) {
	z := planttime.ResolveZone(cfgTimezone)
	switch {
	case z.Source == planttime.SourceEnv || os.Getenv(planttime.EnvZone) != "":
		log.Printf("www: plant timezone %s (from PLANT_TIMEZONE env)", z.Loc)
	case z.Invalid != "":
		log.Printf("www: config timezone %q invalid; keeping %s", z.Invalid, z.Loc)
	case z.Source == planttime.SourceDefault:
		log.Printf("www: plant timezone %s (default; set timezone: in shingocore.yaml)", z.Loc)
	default:
		log.Printf("www: plant timezone %s (from config)", z.Loc)
		// Written ONLY here, as before the resolver moved to planttime: the
		// env and default answers were settled at package init, and a router
		// built without a yaml zone (every parallel test) must not write the
		// package var other requests are reading.
		plantLocation = z.Loc
	}
}

// OfferedPlantTimezone is the plant zone Core offers its Edges on every
// heartbeat ack (main.go → CoreDataService.SetPlantTimezone): the zone Core was
// explicitly told, by applyPlantTimezoneConfig's precedence. PLANT_TIMEZONE
// when set, else the yaml `timezone:`, else "", never planttime.DefaultZone
// (protocol.EdgeHeartbeatAck.Timezone says why), so Core's screens and the
// Edges with no zone of their own show one clock. An invalid PLANT_TIMEZONE is
// offered as written: Core falls back to UTC, and an Edge refuses a zone that
// does not parse (adoptPlantTimezone), so no default goes out in its place.
func OfferedPlantTimezone(cfgTimezone string) string {
	if env := os.Getenv("PLANT_TIMEZONE"); env != "" {
		return env
	}
	return cfgTimezone
}

// plantDayStart truncates t to midnight in the plant timezone. parseMissionFilter
// normalizes its date filters to UTC, so truncating in the raw (UTC) location
// lands on the wrong calendar day for a non-UTC plant — e.g. "today 23:59
// plant-local" (≈05:00Z) truncates to tomorrow's UTC midnight. Always reduce in
// plantLocation so the resulting day matches the plant's calendar.
func plantDayStart(t time.Time) time.Time {
	t = t.In(plantLocation)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, plantLocation)
}

// apiPlantTimezone returns the configured plant timezone so the frontend can
// label date ranges ("Today (CST)") and, eventually, defer window math to the
// server.
func (h *Handlers) apiPlantTimezone(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"tz": plantLocation.String()})
}
