package www

import (
	"log"
	"sync/atomic"
	"time"

	"shingoedge/config"
)

// plantZone is the Edge's one resolution of the plant's IANA timezone, as
// Core's www/plant_timezone.go is Core's: shingoedge.yaml `timezone:`, the key
// engine.ReportingLocation buckets hourly counts by, so display and reporting
// keep one clock. Resolved once in NewRouter, before templates parse, and the
// boot log names the source. Unset or invalid is UTC, not the box's zone
// (resolvePlantLocation). Atomic because NewRouter writes it while a parallel
// test renders; a test that sets a zone still runs serial (usePlantLocation).
// Scar: edge-www-plant-zone-atomic
var plantZone atomic.Pointer[time.Location]

// plantLocation is the plant's zone: UTC until NewRouter resolves one.
func plantLocation() *time.Location {
	if loc := plantZone.Load(); loc != nil {
		return loc
	}
	return time.UTC
}

// resolvePlantLocation is NewRouter's resolution step: an unset or invalid
// zone, or a nil cfg (tests), is UTC, never time.Local.
// PIN: TestResolvePlantLocation_UnsetIsUTCNotTheBoxZone
func resolvePlantLocation(cfg *config.Config) *time.Location {
	if cfg == nil || cfg.Timezone == "" {
		log.Printf("www: plant timezone UTC (unset; set timezone: in shingoedge.yaml)")
		return time.UTC
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		log.Printf("www: config timezone %q invalid (%v); falling back to UTC", cfg.Timezone, err)
		return time.UTC
	}
	return loc
}
