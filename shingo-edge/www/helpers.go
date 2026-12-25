package www

import (
	"encoding/json"
	"html/template"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/shared/planttime"
	"shingoedge/domain"
)

// resolveProcessFromQuery reads the "process" query param and returns the
// matching process. Returns nil for "all" (the caller checks and renders
// every process). Falls back to the first process if none specified.
func resolveProcessFromQuery(r *http.Request, processes []domain.Process) *domain.Process {
	if param := r.URL.Query().Get("process"); param != "" {
		if param == "all" {
			return nil // "All Processes" — caller handles the nil case
		}
		if id, err := strconv.ParseInt(param, 10, 64); err == nil {
			for i := range processes {
				if processes[i].ID == id {
					return &processes[i]
				}
			}
		}
	}
	if len(processes) > 0 {
		return &processes[0]
	}
	return nil
}

// templateFuncs builds the template FuncMap, the same shape as Core's
// helpers.go.
func templateFuncs() template.FuncMap {
	funcs := template.FuncMap{
		"join": strings.Join,
		// uopShown and uopParts are a count as a page shows it above a ratio
		// of 1: the whole UoP (protocol.SplitUOP) and the parts said beside
		// it. uopParts is "" at a ratio of 1, where a page shows the count as
		// it is. Twins: count-words.js countReading and partsWords.
		"uopShown": func(count, ratio int) int {
			u, _ := protocol.SplitUOP(count, ratio)
			return u
		},
		"uopParts": func(count, ratio int) string {
			if ratio <= 1 {
				return ""
			}
			// OWNER-WORDS
			if count == 1 || count == -1 {
				return strconv.Itoa(count) + " part"
			}
			return strconv.Itoa(count) + " parts"
		},
		"truncate": func(s string, n int) string {
			if len(s) <= n {
				return s
			}
			return s[:n] + "..."
		},
		"divPercent": func(a, b int) float64 {
			if b == 0 {
				return 0
			}
			return float64(a) / float64(b) * 100
		},
		"deref": func(p *int64) int64 {
			if p == nil {
				return 0
			}
			return *p
		},
		"brokerHost": func(s string) string {
			if i := strings.LastIndex(s, ":"); i >= 0 {
				return s[:i]
			}
			return s
		},
		"brokerPort": func(s string) string {
			if i := strings.LastIndex(s, ":"); i >= 0 {
				return s[i+1:]
			}
			return ""
		},
		"buildVer": func() string { return buildVer },
		// triggeredByLabel names what completed a changeover in the history
		// panel (domain.Changeover.TriggeredBy).
		"triggeredByLabel": triggeredByLabel,
		// formatTime/formatTimePtr render plant-local through
		// shared/planttime, the one implementation both binaries share, so a
		// Core board and an Edge station show an event on one clock, final at
		// first paint. Nil or zero renders "-", Core's spelling.
		"formatTime": func(t time.Time) template.HTML {
			return planttime.Format(t, plantLocation())
		},
		"formatTimePtr": func(t *time.Time) template.HTML {
			return planttime.FormatPtr(t, plantLocation())
		},
		// plantTZ feeds partials/clock-globals.html's inline window.PLANT_TZ.
		"plantTZ": func() string { return plantLocation().String() },
		// serverClock feeds the same partial's window.SHINGO_CLOCK: the server
		// owns now as it owns the zone, so an elapsed reading differences a
		// server stamp against the server's clock, not the browser's, which on
		// a sim stack is not even the same year (planttime.ServerClock).
		"serverClock": planttime.ServerClockJS,
		// simBadge renders "SIM 2x - 14:07" on a sim stack and NOTHING on a
		// plant. Simulated time labels itself, or a screenshot of the rig reads
		// as a screenshot of a plant.
		"simBadge": func() template.HTML { return planttime.SimBadge(plantLocation()) },
		// formatClock/formatClockSeconds: time-of-day shapes for columns whose
		// deliberately-narrow format is not a full datetime (diagnostics log
		// rows). shared/planttime owns the twins.
		"formatClock":        func(t time.Time) string { return planttime.Clock(t, plantLocation()) },
		"formatClockSeconds": func(t time.Time) string { return planttime.ClockSeconds(t, plantLocation()) },
		"json": func(v any) template.JS {
			b, _ := json.Marshal(v)
			return template.JS(b)
		},
		// faultLine renders a faulted order's sentence and live clock via
		// protocol.BuildFaultLine — the same builder Core's board uses, so the
		// two cannot disagree. Empty for anything not faulted.
		"faultLine": func(o domain.Order) template.HTML {
			if o.Status != protocol.StatusFaulted {
				return template.HTML("")
			}
			var ref protocol.TermRef
			if o.FaultRef != nil {
				ref = *o.FaultRef
			}
			var since, deadline time.Time
			if o.FaultSince != nil {
				since = *o.FaultSince
			}
			if o.FaultDeadline != nil {
				deadline = *o.FaultDeadline
			}
			line := protocol.BuildFaultLine(ref, since, deadline, time.Now().UTC(),
				time.Duration(o.FaultNoticeAfterS)*time.Second)
			// Safe: FaultLine.HTML escapes every interpolated value.
			return template.HTML(line.HTML())
		},
	}
	// assetURL and importMap: an asset's hashed URL and a page's import map,
	// from the handler that serves them (static_assets.go).
	maps.Copy(funcs, staticAssets().FuncMap())
	return funcs
}

// triggeredByLabels are the history panel's words for each triggered_by value
// an ended changeover row carries: those written today, the two older rows
// carry, and manual-forced, the withdrawn prompt-mode one-tap's.
var triggeredByLabels = map[string]string{
	"manual":              "CUTOVER",
	"manual-forced":       "Cut over now, past the gate",
	"auto-catid":          "Automatic: the PLC's part",
	"auto-catid-forced":   "Automatic: the PLC's part counted, past the gate",
	"admin-switch":        "Mark as running",
	"admin-switch-forced": "Mark as running, past the gate",
	"auto-catid-flip":     "Automatic switch: the PLC's part, no changeover",
	"restore":             "Restored at start-up",
	"operator-hmi":        "CUTOVER (before 2026-11)",
	"auto-task-terminal":  "Automatic: tasks done (before 2026-11)",

	domain.TriggeredStartRefused: "Core refused the start",
}

// triggeredByLabel is a triggered_by value's words: "--" for none (in progress,
// or cancelled by a person), the value itself for one this build does not know.
func triggeredByLabel(v string) string {
	if v == "" {
		return "--"
	}
	if l, ok := triggeredByLabels[v]; ok {
		return l
	}
	return v
}
