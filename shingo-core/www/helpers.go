package www

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/shared"
	"shingo/shared/planttime"
	"shingo/shared/swapwords"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/fleet"
	"shingocore/service"
)

// binMoveStatus turns a refused bin move into the status it deserves.
//
// The engine decides which of the three kinds a refusal is, because that is a
// judgement about the plant — a full destination is a conflict, a mistyped node
// is a bad request — and the sentence a person reads is built in the same
// place. This is the whole of what the HTTP layer adds: a number.
//
// Anything that is not a BinMoveError is a fault by definition; it came from
// somewhere that did not classify itself.
func binMoveStatus(err error) int {
	if bm, ok := errors.AsType[*engine.BinMoveError](err); ok {
		switch bm.Kind {
		case engine.BinMoveBadRequest:
			return http.StatusBadRequest
		case engine.BinMoveConflict:
			return http.StatusConflict
		}
	}
	return http.StatusInternalServerError
}

// resolveDropoff loads the node something is being sent to, answering the
// request itself and returning nil if the name is not one.
//
// Naming a node that does not exist is the caller getting their input wrong,
// so it is a 400. The engineer's door returns a plain error for the same
// failure and its wrapper turns everything unrecognised into a 500 — a typo
// there reports that the server is broken.
func (h *Handlers) resolveDropoff(w http.ResponseWriter, nodeName string) *domain.Node {
	destNode, err := h.engine.NodeService().GetByName(nodeName)
	if err != nil {
		h.jsonError(w, "destination node not found: "+nodeName, http.StatusBadRequest)
		return nil
	}
	return destNode
}

// iconSpriteHTML is the vendored Lucide sprite (shared/icons.svg), read once at
// init and injected into layout.html via {{iconSprite}} so page markup can
// reference symbols with <use href="#icon-…">. It's a trusted first-party asset,
// so template.HTML (not user data) is safe here.
var iconSpriteHTML = func() template.HTML {
	b, err := fs.ReadFile(shared.Files, "icons.svg")
	if err != nil {
		return ""
	}
	return template.HTML(b)
}()

func (h *Handlers) jsonOK(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

func (h *Handlers) jsonSuccess(w http.ResponseWriter) {
	h.jsonOK(w, map[string]string{"status": "ok"})
}

func (h *Handlers) jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// parseIDParam extracts an int64 ID from query param or form value.
// Returns 0, false on error (writes JSON 400 response).
func (h *Handlers) parseIDParam(w http.ResponseWriter, r *http.Request, key string) (int64, bool) {
	s := r.URL.Query().Get(key)
	if s == "" {
		s = r.FormValue(key)
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		h.jsonError(w, "invalid "+key, http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

// queryIDs reads a comma-separated list of ids from one query value (?ids=1,2),
// skipping any entry that is not a positive integer, and keeps the first limit.
func queryIDs(q url.Values, key string, limit int) []int64 {
	var ids []int64
	for part := range strings.SplitSeq(q.Get(key), ",") {
		if len(ids) == limit {
			break
		}
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

// parseJSON decodes the request body as JSON into dst.
// Returns false on error (writes JSON 400 response).
func (h *Handlers) parseJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		h.jsonError(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

// canCancelStatus reports whether a cancel control should render for an order
// in this status: the status half of engine.CancelOrder's refusal
// (OrderFinishedError), derived from the predicates so a new status in
// protocol/status.go cannot reopen a gap. The other half is not a status: a
// cart set down while its order still reads in_transit is refused too, so for
// that moment the button shows and the press answers 409. Exposed as
// {{canCancel}} and the enriched order's `can_cancel`, so the list rows and the
// manifest agree by construction.
// Scar: www-cancel-from-predicates
func canCancelStatus(s protocol.Status) bool {
	return !dispatch.IsPostDelivery(s) && !protocol.IsTerminal(s)
}

// canHardReleaseOrder reports whether the engineer's release should render for
// this order: a staged wait Core owns (dispatch.CoreOwnsWaitAt), computed
// here like canCancelStatus so the button appears only where the handler acts.
//
// A station-owned wait is released from the station's board by the person who
// can see the cell; Core cannot see whether that cell is clear. An untagged wait reads as station-owned
// (protocol.IsStationWaitKind), and so does every position of a sequential A/B
// changeover, whose release is the guarded click on the line's own board.
func canHardReleaseOrder(o *domain.Order) bool {
	if o == nil || o.Status != protocol.StatusStaged {
		return false
	}
	return dispatch.CoreOwnsWaitAt(o.StepsJSON, o.WaitIndex)
}

// stationNamer resolves an opaque station identity to the operator's label.
// Satisfied by *service.NodeService; an interface here so the template layer
// does not reach into the service package for one method, and so tests can
// render pages without a database.
type stationNamer interface {
	StationName(station string) string
}

// orderRoute is an order's route as the order-route partial draws it: every
// stop (the strip's title) and the strip laid out from them.
type orderRoute struct {
	Stops []domain.RouteStop
	View  domain.RouteView
}

// routeStateWords is a stop's state as the strip's title and the pop-up
// timeline say it in words; a stop still to come says nothing. The scripts
// spell it in routeStateLabel (static/components/route-strip.js), held to this
// by TestOrderRouteRuleMatchesThePopup.
var routeStateWords = map[domain.RouteState]string{
	domain.RoutePassed: "passed",
	domain.RouteLeft:   "left",
	domain.RouteHere:   "robot here",
	domain.RouteNext:   "next",
	domain.RouteFinal:  "final",
}

// templateFuncs builds the shared FuncMap.
//
// namer may be nil — that is the no-database case (tests, template parse
// checks) and it renders raw station ids, which is exactly what the fallback
// does when a station has no registry row. There is deliberately no separate
// "no namer" rendering path to keep in sync with the real one.
func templateFuncs(namer stationNamer) template.FuncMap {
	stationName := func(station string) string {
		if namer == nil {
			return station
		}
		return namer.StationName(station)
	}
	funcs := template.FuncMap{
		// orderRoute is an order's route for the order-route partial: the one
		// rule (domain.RouteStops, where the robot is read off the row's
		// steps_done) and its strip (domain.RouteViewOf). No read of its own.
		"orderRoute": func(o *domain.Order) orderRoute {
			stops := domain.RouteStops(o)
			return orderRoute{Stops: stops, View: domain.RouteViewOf(stops, o.Status)}
		},
		"routeStateWords": func(s domain.RouteState) string { return routeStateWords[s] },
		// swapWord is a swap type's word as every screen says it, from the one
		// table the Edge's screens read too (shared/swapwords): the Test
		// Orders page's swap-type pickers.
		"swapWord": func(mode string) string { return swapwords.Word(protocol.SwapMode(mode)) },

		"simMode":    simModeEnabled, // dev speed top-strip gate; false in prod builds
		"iconSprite": func() template.HTML { return iconSpriteHTML },
		"canCancel":  canCancelStatus,
		// orderStatusFilters: the orders board's status chips, one per status an
		// order can hold (handlers_orders.go). A func rather than page data so
		// every render of the page draws the one list.
		"orderStatusFilters": func() []orderStatusFilter { return orderStatusFilters },

		// stationName renders the operator's label for an Edge station
		// identity, and nothing else: a SEER fleet station
		// (mission_events.rds_station) is another namespace. Core's own order
		// sources and the '*' broadcast have no registry row and render as
		// themselves, which is why there is no error case.
		"stationName": stationName,
		// requesterName is who asked for an order, in words.
		"requesterName": func(o *domain.Order) string {
			return service.RequesterName(o.RecoversOrderID, o.Requester(), stationName)
		},
		"timeAgo": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			d := time.Since(t)
			switch {
			case d < time.Minute:
				return "just now"
			case d < time.Hour:
				m := int(d.Minutes())
				if m == 1 {
					return "1 minute ago"
				}
				return fmt.Sprintf("%d minutes ago", m)
			case d < 24*time.Hour:
				h := int(d.Hours())
				if h == 1 {
					return "1 hour ago"
				}
				return fmt.Sprintf("%d hours ago", h)
			default:
				days := int(d.Hours() / 24)
				if days == 1 {
					return "1 day ago"
				}
				return fmt.Sprintf("%d days ago", days)
			}
		},
		// formatTime/formatTimePtr render plant-local via shared/planttime —
		// the ONE implementation both binaries share, so a core board and an
		// edge station cannot show the same event on different clocks. First
		// paint is correct and final; there is no UTC-then-convert flicker.
		"formatTime": func(t time.Time) template.HTML {
			return planttime.Format(t, plantLocation)
		},
		"formatTimePtr": func(t *time.Time) template.HTML {
			return planttime.FormatPtr(t, plantLocation)
		},
		// plantTZ feeds the layout's inline `window.PLANT_TZ = "{{ plantTZ }}"`.
		// A template function, not handler data, so no per-render plumbing:
		// one registration makes the zone available to every page.
		"plantTZ": func() string { return plantLocation.String() },
		// serverClock feeds the head's inline `window.SHINGO_CLOCK = {{serverClock}}`.
		// THE SERVER OWNS NOW, the same way it owns the zone: every elapsed
		// reading in the UI used to difference a server stamp against the
		// BROWSER's clock, which on the sim rig are not the same year. See
		// planttime.ServerClock.
		"serverClock": planttime.ServerClockJS,
		// simBadge renders "SIM 2x - 14:07" on a sim stack and NOTHING on a
		// plant. Simulated time labels itself, or a screenshot of the rig reads
		// as a screenshot of a plant.
		"simBadge": func() template.HTML { return planttime.SimBadge(plantLocation) },
		// formatClock/formatClockSeconds: time-of-day shapes for columns whose
		// deliberately-narrow format is not a full datetime (demand-episode
		// lists, diagnostics log rows). shared/planttime owns the twins.
		"formatClock":        func(t time.Time) string { return planttime.Clock(t, plantLocation) },
		"formatClockSeconds": func(t time.Time) string { return planttime.ClockSeconds(t, plantLocation) },
		// formatDayClock: "Jan 02 15:04" plant-local — trend tables whose
		// buckets span more than a day need the date, unlike formatClock's
		// same-day columns.
		"formatDayClock": func(t time.Time) string {
			return t.In(plantLocation).Format("Jan 02 15:04")
		},
		// formatTimeSeconds: formatTime's full stamp with seconds, for a column
		// whose rows can share a minute (the board's Created column). Same
		// <time data-utc> shape as planttime.Format; Core-only until a second
		// surface needs it (docs/shared-layer-promotion.md).
		"formatTimeSeconds": func(t time.Time) template.HTML {
			if t.IsZero() {
				return template.HTML("-")
			}
			return template.HTML(`<time data-utc="` + t.UTC().Format(time.RFC3339) + `">` +
				t.In(plantLocation).Format("Jan 2, 2006 15:04:05 MST") + `</time>`)
		},
		"statusColor": func(status string) string {
			switch protocol.Status(status) {
			case protocol.StatusPending:
				return "bg-yellow-100 text-yellow-800"
			case protocol.StatusDispatched:
				return "bg-blue-100 text-blue-800"
			case protocol.StatusInTransit:
				return "bg-indigo-100 text-indigo-800"
			case protocol.StatusDelivered, protocol.StatusConfirmed:
				return "bg-green-100 text-green-800"
			case protocol.StatusFailed:
				return "bg-red-100 text-red-800"
			case protocol.StatusCancelled:
				return "bg-gray-100 text-gray-800"
			default:
				return "bg-gray-100 text-gray-800"
			}
		},
		"upper": strings.ToUpper,
		"lower": strings.ToLower,
		"add": func(a, b int) int {
			return a + b
		},
		"deref": func(p *int64) int64 {
			if p == nil {
				return 0
			}
			return *p
		},
		"robotState": func(r fleet.RobotStatus) string {
			return r.State()
		},
		"pct": func(f float64) string {
			return fmt.Sprintf("%.0f", f)
		},
		"f1": func(f float64) string {
			return fmt.Sprintf("%.1f", f)
		},
		// f2 prints a localization confidence as the vendor publishes it: two
		// decimals, no rescaling, so it matches RoboShop. Negative zero renders
		// as 0.00, not "-0.00" (a broken-looking display); the stored value
		// keeps its sign. PIN: TestF2_NormalisesNegativeZero
		"f2": func(f float64) string {
			if f == 0 {
				f = 0
			}
			return fmt.Sprintf("%.2f", f)
		},
		// confidenceBand maps a localization confidence onto the health-chip
		// vocabulary at the vendor's own operator thresholds (>0.8 green,
		// >0.3 yellow, else red), so this HMI and the fleet manager agree.
		// The pill prints its value, which is what exempts it from the 3:1
		// boundary floor (docs/ui-style-guide.md); it is never icon-only.
		"confidenceBand": func(f float64) string {
			switch {
			case f >= 0.80:
				return "chip-ok"
			case f >= 0.30:
				return "chip-near"
			default:
				return "chip-below"
			}
		},
		"nodeColor": func(count, _ int) string {
			return "" // Styling handled via tile state CSS classes
		},
	}
	// assetURL and importMap: an asset's hashed URL and a page's import map,
	// from the handler that serves them (static_assets.go).
	maps.Copy(funcs, staticAssets().FuncMap())
	return funcs
}
