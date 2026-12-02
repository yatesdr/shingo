package planttime

import (
	"os"
	"time"
)

// EnvZone is the environment variable that names Core's plant zone ahead of
// the yaml `timezone:` key, kept so a deployment that sets it does not move.
const EnvZone = "PLANT_TIMEZONE"

// DefaultZone is what an unconfigured Core resolves to. UTC because visibly
// wrong beats plausibly right: an unset zone shows as nobody's plant clock
// rather than a subtly shifted local one. The deploy order that follows is
// beside Core's www plantLocation.
const DefaultZone = "UTC"

// Where a Zone came from.
const (
	SourceEnv     = "env"
	SourceConfig  = "config"
	SourceDefault = "default"
)

// Zone is Core's resolved plant timezone and the knob that produced it. It
// lives here, not in www, so anything that needs the plant's clock asks the
// one resolver Core's screens use (www's plantLocation; the engine gives the
// dispatcher the same zone).
type Zone struct {
	Loc    *time.Location
	Source string // SourceEnv, SourceConfig or SourceDefault
	// Invalid is a zone name that was given but did not load; Loc is then the
	// fallback and Source says which.
	Invalid string
}

// Set reports whether someone named the plant's zone and it loaded. A Zone
// that is not Set is UTC by default, which is nobody's wall clock, so a
// plant-local window read against it means nothing.
func (z Zone) Set() bool { return z.Source != SourceDefault }

// ResolveZone resolves Core's plant zone: PLANT_TIMEZONE when it is set, else
// cfgTimezone (the yaml `timezone:`), else UTC. An env var or yaml zone that
// does not load falls back to UTC with Invalid set; a bad env var does not
// consult the yaml, which would hide the typo in the operator's override. Each
// call loads the location afresh.
// PIN: TestResolveZone
func ResolveZone(cfgTimezone string) Zone {
	if env := os.Getenv(EnvZone); env != "" {
		if loc, err := time.LoadLocation(env); err == nil {
			return Zone{Loc: loc, Source: SourceEnv}
		}
		return Zone{Loc: time.UTC, Source: SourceDefault, Invalid: env}
	}
	if cfgTimezone == "" {
		return Zone{Loc: time.UTC, Source: SourceDefault}
	}
	loc, err := time.LoadLocation(cfgTimezone)
	if err != nil {
		return Zone{Loc: time.UTC, Source: SourceDefault, Invalid: cfgTimezone}
	}
	return Zone{Loc: loc, Source: SourceConfig}
}
