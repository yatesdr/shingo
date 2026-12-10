// Package globalparams parses the robot global-parameter set that RoboKit
// #1400 returns (RoboShop's Parameter Configuration), flattens it into
// comparison rows, and answers the two comparisons the Robots page's Global
// Parameter tab renders: value vs the robot's OWN default, and value vs a
// chosen master robot.
//
// It mirrors deviceconfig: a top-level package owning a vendor robot
// artifact's shape so neither rds (the wire) nor www (the page) has to.
// www, engine and service import no shingocore/rds; only the seerrds adapter
// talks to it.
//
// The parse target is measured live, read-only, at both plants
// 2026-12-10 (projects/global-param-comparison-2026-12-10/evidence — the
// standard-format record this package implements):
//
//   - The #11400 response is `{<plugin>: {<param>: {value, defaultValue,
//     minValue, maxValue, desc, group, advanced, type}}} + create_on + ret_code`.
//     A plugin MAY be null (measured on the fixture: OpticalMotionCapture,
//     RFIDSensor, SoundPlayer and TaskManager are the four null keys of its
//     26 top-level keys) — null is a plugin with no params, not an error.
//   - Springfield AMR-02/03 (SJV-SW600, v3.4.8.0011): 552 params over 20
//     non-null plugins, ~100 KB, ~0.5 s through the relay. Same param set on
//     Hopkinsville's W1500SL on the same firmware — the two models share the
//     global-parameter surface; only firmware diverges it (AMR-01 on
//     v3.4.8.6111: 561 params, 22/13 presence diffs vs the fleet).
//   - Param names are unique across plugins for 549 of 552 params; only
//     ModbusIP (×2) and ModbusPort (×3) collide, so the display shows the
//     plugin qualifier ONLY on colliding names (the deviceconfig
//     disambiguation rule: the qualifier reappears only when needed).
//   - No credential-keyed param was measured on either model (checked
//     password/passwd/pwd/secret/token/密码). Sanitize is kept anyway — it is
//     the family's discipline, not evidence of a live key.
package globalparams

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"shingocore/deviceconfig"
)

// FloatTolerance is the absolute tolerance for FLOAT/DOUBLE equality in the
// modified and master comparisons. Measured (2026-12-10, both plants): the
// worst value-vs-default noise is 1.0e-5 (MaxSpinRotAcc — one firmware build
// truncates 30 to five decimals, 29.99999; the other carries
// 29.999999999999996) while the smallest deliberate modification is 6.0e-2
// (ObsExpansion 0.1 → 0.04). 1e-4 sits a decade above the noise and three
// below the tweaks; 1e-6 was considered and rejected as below the observed
// noise. Ints, bools and strings compare exactly.
const FloatTolerance = 1e-4

// Entry is one parameter as #1400 reports it. Value and DefaultValue are the
// RAW JSON values (bool, string or number — every type measured fits `any`);
// the canonical comparison strings are ValueString() of each.
type Entry struct {
	Value        any    `json:"value"`
	DefaultValue any    `json:"defaultValue"`
	MinValue     any    `json:"minValue"`
	MaxValue     any    `json:"maxValue"`
	Desc         string `json:"desc"`
	Group        string `json:"group"`
	Advanced     bool   `json:"advanced"`
	Type         string `json:"type"`
}

// Set is one robot's whole parsed #11400 response: plugin → param → entry.
type Set map[string]map[string]Entry

// Pull is one robot's latest stored pull as the service hands it to the
// view: the flattened rows (the FULL set — see the package comment) plus the
// pull's provenance. The deviceconfig.Pull shape.
type Pull struct {
	Vehicle  string
	PulledAt time.Time
	RawSHA   string
	Rows     []Row
}

// Row is one parameter of one robot, flattened — the unit the tab stores per
// pull and compares across robots. Value and Default are the canonical
// strings; Modified is Value vs Default under the type-aware rule.
type Row struct {
	Plugin   string `json:"plugin"`
	Param    string `json:"param"`
	Value    string `json:"value"`
	Default  string `json:"default"`
	Desc     string `json:"desc"`
	Group    string `json:"group"`
	Advanced bool   `json:"advanced"`
	Type     string `json:"type"`
}

// Modified reports whether the row's value differs from its own robot's
// default, under the type-aware rule (floats tolerate; everything else exact).
func (r Row) Modified() bool {
	return !Equal(r.Type, r.Value, r.Default)
}

// Parse decodes a #11400 response body. The top level is a map of plugin →
// param map; create_on/ret_code (and any non-map value, including the
// measured null plugins) are skipped by shape, not by an allowlist, because
// the plugin set varies by firmware. WITHIN a plugin, entries parse
// PER-ENTRY: one malformed entry (a firmware writing `"advanced": 0`, a
// non-object value) costs THAT param, never its whole plugin — round 1,
// indigo-kestrel #1: the whole-plugin drop was silent per-plugin data loss
// behind a 200. The skipped count is returned so the pull handler can log
// it; nothing else silently vanishes.
//
// A body with no parameters at all is rejected: the relay's bare-envelope
// failure mode (a 56-byte {"code":0}) would otherwise parse as an empty set
// and be stored as "this robot has no parameters" (the GeneralRobokitAPI
// size floor catches the usual case; this is the belt under it).
func Parse(raw []byte) (set Set, skippedEntries int, err error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, 0, fmt.Errorf("globalparams parse: %w", err)
	}
	out := Set{}
	total := 0
	for plugin, body := range top {
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(body, &entries); err != nil {
			continue // create_on, ret_code, or any future scalar key: not a plugin
		}
		if len(entries) == 0 {
			continue // the measured null plugins (json null → nil map), and empty maps
		}
		params := make(map[string]Entry, len(entries))
		for name, entryBody := range entries {
			// A literal null entry is a no-op into a struct field (encoding/
			// json), which would keep a ghost row with empty value/default —
			// skip it and count it, same as a malformed entry (round 2,
			// indigo-kestrel #4).
			if string(entryBody) == "null" {
				skippedEntries++
				continue
			}
			var e Entry
			if err := json.Unmarshal(entryBody, &e); err != nil {
				skippedEntries++
				continue // one bad entry costs one param, not the plugin
			}
			params[name] = e
		}
		if len(params) == 0 {
			continue // a plugin whose every entry failed: nothing to keep
		}
		out[plugin] = params
		total += len(params)
	}
	if total == 0 {
		return nil, 0, fmt.Errorf("globalparams parse: no parameters in body (%d top-level keys, %d skipped entries)", len(top), skippedEntries)
	}
	return out, skippedEntries, nil
}

// Rows flattens the set, deterministically ordered (plugin, then param) —
// the invisible sort the tab's flat row list inherits. Every parameter is
// included, not just modified ones: the store keeps the FULL set (the
// project's option B — default drift is visible only if every value is
// kept), and the display filters.
func (s Set) Rows() []Row {
	out := make([]Row, 0, 256)
	for plugin, params := range s {
		for name, e := range params {
			out = append(out, Row{
				Plugin:   plugin,
				Param:    name,
				Value:    ValueString(e.Value),
				Default:  ValueString(e.DefaultValue),
				Desc:     e.Desc,
				Group:    e.Group,
				Advanced: e.Advanced,
				Type:     e.Type,
			})
		}
	}
	// Sort here rather than at every read: the same order serves the store,
	// the view and the tests, and callers must not depend on map iteration.
	SortRows(out)
	return out
}

// SortRows orders rows by (Plugin, Param).
func SortRows(rows []Row) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rowLess(rows[j], rows[j-1]); j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}

func rowLess(a, b Row) bool {
	if a.Plugin != b.Plugin {
		return a.Plugin < b.Plugin
	}
	return a.Param < b.Param
}

// ValueString renders a JSON value as the comparison string: bools as
// true/false, strings verbatim, numbers as Go prints them (a float64 30 is
// "30"; 29.999999999999996 stays itself — the display is honest to what the
// robot sent; the tolerance in Equal is what keeps float noise out of the
// comparison, not a rounding of the string). nil (a param with no value
// field) is "".
func ValueString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case bool:
		return strconv.FormatBool(t)
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'g', -1, 64)
	default:
		return fmt.Sprintf("%v", t)
	}
}

// Equal is the type-aware comparison the tab's two questions run on: for
// float/double params, values are parsed and compared within FloatTolerance
// (the MaxSpinRotAcc lesson — exact double equality would call
// 29.99999 ≠ 29.999999999999996 "modified"); every other type, and any
// float that fails to parse, compares as exact strings.
func Equal(typ, a, b string) bool {
	if strings.EqualFold(typ, "float") || strings.EqualFold(typ, "double") {
		fa, errA := strconv.ParseFloat(a, 64)
		fb, errB := strconv.ParseFloat(b, 64)
		if errA == nil && errB == nil {
			d := fa - fb
			if d < 0 {
				d = -d
			}
			return d <= FloatTolerance
		}
	}
	return a == b
}

// Sanitize fingerprints credential-keyed params' values in place, mirroring
// deviceconfig.Sanitize's discipline: credentials never reach disk. No
// credential-keyed param exists in the measured sets of either model — this
// is the guard that holds the day one appears, not a live fix; the measured
// fact is recorded so nobody mistakes the guard for evidence.
func Sanitize(s Set) {
	for _, params := range s {
		for name, e := range params {
			if !deviceconfig.CredentialKey(name) {
				continue
			}
			if str, ok := e.Value.(string); ok && str != "" {
				e.Value = deviceconfig.Fingerprint(str)
			}
			if str, ok := e.DefaultValue.(string); ok && str != "" {
				e.DefaultValue = deviceconfig.Fingerprint(str)
			}
			params[name] = e
		}
	}
}
