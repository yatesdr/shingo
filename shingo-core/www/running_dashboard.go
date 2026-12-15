package www

// running_dashboard.go — the Active Running Dashboard: one wall page over the
// inventory loop's rows. Per line it shows what is running, the count at each
// window, how long until the window's auto reorder fires, and what is already
// on the way; per line it also shows the supermarket slots that feed it, with
// their UOP thresholds. Public like the operator screens it summarizes — it
// reads the same loop /inventory renders, grouped by the rows' own process.

import (
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"shingo/protocol/clock"
	"shingocore/service"
)

// runningDashboard is the wall's payload: one group per line, its windows and
// the supermarket slots that feed them, and the moment the snapshot was taken.
type runningDashboard struct {
	GeneratedAt string         `json:"generated_at"`
	Groups      []runningGroup `json:"groups"`
}

// runningGroup is one line: the windows claiming its running style, and the
// supermarket slots whose parts a running style of the line consumes.
type runningGroup struct {
	Name    string          `json:"name"`
	Windows []runningWindow `json:"windows"`
	Slots   []runningSlot   `json:"slots"`
}

// runningWindow is a line row: the count at the window, the reorder point the
// Edge set, and the time until that reorder fires at the window's rate.
type runningWindow struct {
	Node                string   `json:"node"`
	Payload             string   `json:"payload"`
	Role                string   `json:"role,omitempty"`
	InBin               *int     `json:"in_bin,omitempty"`
	ReorderPoint        int      `json:"reorder_point"`
	Pack                int      `json:"pack"`
	CycleSeconds        *float64 `json:"cycle_seconds,omitempty"`
	UntilReorderSeconds *float64 `json:"until_reorder_seconds,omitempty"`
	Coming              int      `json:"coming"`
	State               string   `json:"state"`
}

// runningSlot is a supermarket row: the in-loop count against the UOP
// threshold, and whether a refill is already coming.
type runningSlot struct {
	Node      string `json:"node"`
	Payload   string `json:"payload"`
	InLoop    *int   `json:"in_loop,omitempty"`
	Threshold int    `json:"threshold"`
	Pack      int    `json:"pack"`
	Coming    int    `json:"coming"`
	State     string `json:"state"`
}

// handleRunningDashboard renders the wall page. The data rides its own public
// read; the page fetches and redraws, as the maintenance kiosk does.
func (h *Handlers) handleRunningDashboard(w http.ResponseWriter, r *http.Request) {
	h.renderBare(w, "running-dashboard.html", map[string]any{})
}

// apiRunningDashboard is the page's one read: the inventory loop grouped by
// the rows' process. GET /api/running
func (h *Handlers) apiRunningDashboard(w http.ResponseWriter, r *http.Request) {
	v, err := h.engine.InventoryService().Loop(r.Context(), clock.Now(), h.engine.AppConfig().Sourceability.RateWindow)
	if err != nil {
		http.Error(w, "running dashboard: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(buildRunningDashboard(v, clock.Now().UTC())); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// buildRunningDashboard groups the loop's rows into the wall's view, pure so
// the pins hold it without an engine.
func buildRunningDashboard(v service.LoopView, now time.Time) runningDashboard {
	// The lead times by payload: a window whose count would run dry inside its
	// own replenishment lead is amber even before the reorder point trips.
	lead := map[string]float64{}
	for _, r := range v.Rows {
		if r.Kind == "loader" && r.LeadSeconds != nil {
			lead[r.PayloadCode] = *r.LeadSeconds
		}
	}

	groups := map[string]*runningGroup{}
	var names []string
	for _, r := range v.Rows {
		g := r.Group
		if g == "" {
			continue // stock no running line claims: the wall shows running lines
		}
		grp := groups[g]
		if grp == nil {
			grp = &runningGroup{Name: g}
			groups[g] = grp
			names = append(names, g)
		}
		if r.Kind == "line" {
			grp.Windows = append(grp.Windows, runningWindowFrom(r, lead))
		} else {
			grp.Slots = append(grp.Slots, runningSlotFrom(r))
		}
	}
	sort.Strings(names)
	out := runningDashboard{GeneratedAt: now.Format(time.RFC3339)}
	for _, name := range names {
		out.Groups = append(out.Groups, *groups[name])
	}
	return out
}

// runningWindowFrom converts one line row: the time until the reorder fires is
// the count's distance to the reorder point at the window's rate — zero once
// the point is reached (the demand is due now). A window with no bin is due
// now by definition: nothing stands there to consume.
func runningWindowFrom(r service.LoopRow, lead map[string]float64) runningWindow {
	w := runningWindow{
		Node: r.Node, Payload: r.PayloadCode, Role: r.Role,
		InBin: r.InBin, ReorderPoint: r.ReorderPoint, Pack: r.Pack,
		CycleSeconds: r.CycleSeconds, Coming: r.Coming,
	}
	if r.Beyond {
		w.State = "red"
		w.UntilReorderSeconds = new(float64)
		*w.UntilReorderSeconds = 0
		return w
	}
	if r.InBin != nil && r.CycleSeconds != nil {
		left := float64(*r.InBin - r.ReorderPoint)
		if r.Role == "produce" {
			left = float64(r.ReorderPoint - *r.InBin)
		}
		if left < 0 {
			left = 0
		}
		until := left * *r.CycleSeconds
		w.UntilReorderSeconds = &until
		if l, ok := lead[r.PayloadCode]; ok && until <= l {
			w.State = "amber" // the reorder fires inside the replenishment lead
			return w
		}
	}
	if w.State == "" {
		w.State = "green"
	}
	return w
}

// runningSlotFrom converts one supermarket row: red past the UOP threshold,
// amber within a fifth above it, green clear — the inventory meter's rule.
func runningSlotFrom(r service.LoopRow) runningSlot {
	s := runningSlot{
		Node: r.Node, Payload: r.PayloadCode, InLoop: r.InLoop,
		Threshold: r.Threshold, Pack: r.Pack, Coming: r.Coming,
	}
	switch {
	case r.Beyond:
		s.State = "red"
	case r.InLoop != nil && float64(*r.InLoop) < float64(r.Threshold)*1.2:
		s.State = "amber"
	default:
		s.State = "green"
	}
	return s
}
