package globalparams

import (
	"sort"
	"time"
)

// View is what GET /api/robots/global-params returns: the union rows over
// every robot's latest pull, each carrying that robot's value AND its own
// default. The comparison the page runs — modified vs own default, and
// differs-from-master — is deliberately CLIENT-side over this payload: the
// master is a dropdown and switching it must not refetch (the project's
// settled spec). So unlike deviceconfig.BuildMatrix, no cell states are
// computed here; the browser renders them from (value, default) pairs with
// the same Equal rule, reimplemented in JS.
type View struct {
	Vehicles []string          `json:"vehicles"`  // PULLED robots only, in column order — the master dropdown's option list
	Fleet    []string          `json:"fleet"`     // every robot the fleet lists (pull candidates, incl. never-pulled) — the pull loop walks this
	PulledAt map[string]string `json:"pulled_at"` // vehicle → RFC3339, "" never: every listed vehicle has a pull
	Rows     []ViewRow         `json:"rows"`      // the FULL union — the page filters to interesting rows
	CanPull  bool              `json:"can_pull"`  // set by the handler, not here
}

// ViewRow is one parameter across the fleet. Plugin and Param are the row's
// identity; Display is the name the page shows — the bare param name,
// qualified ("ModbusIP (NetProtocol)") ONLY on the names that collide across
// plugins (measured: 549 of 552 unique; ModbusIP ×2, ModbusPort ×3), the
// deviceconfig disambiguation rule.
type ViewRow struct {
	Plugin   string              `json:"plugin"`
	Param    string              `json:"param"`
	Display  string              `json:"display"`
	Group    string              `json:"group"`
	Desc     string              `json:"desc"`
	Type     string              `json:"type"`
	Advanced bool                `json:"advanced"`
	Cells    map[string]ViewCell `json:"cells"`
}

// ViewCell is one robot's parameter: its value and its OWN default — the
// pair every cell state derives from (modified: v ≠ d; at-default: v == d;
// drift-red: v == d AND v ≠ the master's v, shown as "value (Default)").
type ViewCell struct {
	Value   string `json:"v"`
	Default string `json:"d"`
}

// BuildView assembles the fleet view over the latest pulls. Vehicles must
// already be in column order (the handler's natural-order sort); every
// vehicle in it must have a pull — a robot never pulled has no column, the
// master dropdown only lists successfully pulled robots, and a robot the
// fleet no longer lists keeps its column from its stored pull (the
// deviceconfig rule: the page's question is fleet-wide).
func BuildView(vehicles []string, pulls map[string]Pull) View {
	v := View{Vehicles: vehicles, PulledAt: map[string]string{}, Rows: []ViewRow{}}
	for _, id := range vehicles {
		if p, ok := pulls[id]; ok {
			v.PulledAt[id] = p.PulledAt.Format(time.RFC3339)
		}
	}
	// Union of rows across pulls; row metadata comes from the first vehicle
	// (in the given order) that has the param, so it is deterministic and
	// the fleet's own order — not map iteration — decides.
	index := map[[2]string]int{}
	for _, id := range vehicles {
		p, ok := pulls[id]
		if !ok {
			continue
		}
		for _, r := range p.Rows {
			key := [2]string{r.Plugin, r.Param}
			i, seen := index[key]
			if !seen {
				v.Rows = append(v.Rows, ViewRow{
					Plugin: r.Plugin, Param: r.Param,
					Group: r.Group, Desc: r.Desc, Type: r.Type, Advanced: r.Advanced,
					Cells: map[string]ViewCell{},
				})
				index[key] = len(v.Rows) - 1
				i = len(v.Rows) - 1
			}
			v.Rows[i].Cells[id] = ViewCell{Value: r.Value, Default: r.Default}
		}
	}
	SortViewRows(v.Rows)
	qualifyCollisions(v.Rows)
	return v
}

// SortViewRows orders rows by (Plugin, Param) — the deterministic, invisible
// order the flat display inherits.
func SortViewRows(rows []ViewRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Plugin != rows[j].Plugin {
			return rows[i].Plugin < rows[j].Plugin
		}
		return rows[i].Param < rows[j].Param
	})
}

// qualifyCollisions rewrites Display on the rows whose param name is carried
// by more than one plugin: bare names everywhere else, "param (plugin)" on
// the collisions. Row sets from different firmwares can disagree about which
// names collide; this runs over whatever union it is given.
func qualifyCollisions(rows []ViewRow) {
	byName := map[string][]int{}
	for i, r := range rows {
		byName[r.Param] = append(byName[r.Param], i)
	}
	for _, idxs := range byName {
		if len(idxs) < 2 {
			for _, i := range idxs {
				rows[i].Display = rows[i].Param
			}
			continue
		}
		for _, i := range idxs {
			rows[i].Display = rows[i].Param + " (" + rows[i].Plugin + ")"
		}
	}
}

// RobotRow is one robot's row in the PULL response: the full flattened set
// with the display name resolved over that robot's own rows (a robot's
// collisions are the fleet's in practice — same param surface per firmware —
// and a divergence here shows up as a differently-qualified name, which is
// the honest cell for a differently-shaped robot).
type RobotRow struct {
	Row
	Display string `json:"display"`
}

// WithDisplay resolves display names over one robot's row set — the pull
// response's shape, so the page's incremental table treats a pull's rows and
// the GET's rows identically.
func WithDisplay(rows []Row) []RobotRow {
	view := make([]ViewRow, 0, len(rows))
	for _, r := range rows {
		view = append(view, ViewRow{Plugin: r.Plugin, Param: r.Param})
	}
	qualifyCollisions(view)
	out := make([]RobotRow, len(rows))
	for i, r := range rows {
		out[i] = RobotRow{Row: r, Display: view[i].Display}
	}
	return out
}
