package www

// running_dashboard_test.go — the wall's grouping and its state logic, pure
// over the loop's rows: the rows group by their process, a window past its
// reorder point reads red, a window whose count would run dry inside its own
// replenishment lead reads amber, and the supermarket slots carry the
// inventory meter's rule. The fixture is rows only — no engine, no database.

import (
	"testing"

	"shingo/protocol/clock"
	"shingocore/service"
)

func row(kind, group, node, payload string, inLoop *int, threshold, reorder, pack int, cycle, cover *float64, beyond, coming bool) service.LoopRow {
	r := service.LoopRow{
		Kind: kind, Group: group, Node: node, PayloadCode: payload,
		Pack: pack, Threshold: threshold, ReorderPoint: reorder,
		CycleSeconds: cycle, CoverSeconds: cover, Coming: coming2int(coming),
	}
	if kind == "loader" {
		r.InLoop = inLoop
	} else {
		r.InBin = inLoop
	}
	if beyond {
		r.Beyond = true
	}
	return r
}

func coming2int(b bool) int {
	if b {
		return 1
	}
	return 0
}

func f(v float64) *float64 { return &v }
func i(v int) *int         { return &v }

// TestRunningDashboard_GroupsByProcess: the rows group under their process's
// name, the windows and the supermarket slots separate, and stock no running
// line claims stays off the wall.
func TestRunningDashboard_GroupsByProcess(t *testing.T) {
	t.Parallel()
	v := service.LoopView{Rows: []service.LoopRow{
		row("line", "SNF2", "ALN_001", "74959-6SA0A.06", i(3000), 0, 65, 3600, f(27.27), f(100000), false, false),
		row("loader", "SNF2", "SMN_017", "74959-6SA0A.06", i(4792), 3600, 0, 3600, nil, nil, false, false),
		row("loader", "", "SMN_030", "63144-6TA1A.10", i(10), 0, 0, 801, nil, nil, false, false),
	}}
	dash := buildRunningDashboard(v, clock.Now().UTC(), nil)
	if len(dash.Groups) != 1 {
		t.Fatalf("groups = %+v, want SNF2 alone (the ungrouped stock stays off)", dash.Groups)
	}
	g := dash.Groups[0]
	if g.Name != "SNF2" || len(g.Windows) != 1 || len(g.Slots) != 1 {
		t.Fatalf("SNF2 group = %+v, want one window and one slot", g)
	}
}

// TestRunningDashboard_TheStatesReadTheTrigger: a window at or under its
// reorder point is red with the reorder due now; a window whose count would
// run dry inside its own replenishment lead is amber; clear stock is green.
func TestRunningDashboard_TheStatesReadTheTrigger(t *testing.T) {
	t.Parallel()
	v := service.LoopView{Rows: []service.LoopRow{
		// at the reorder point: red, due now
		row("line", "SNF2", "ALN_001", "74959-6SA0A.06", i(65), 0, 65, 3600, f(27.27), f(600), true, false),
		// inside the lead: amber (the lead reads from the part's slot row)
		row("line", "SNF2", "ALN_002", "74959-6SA0B.06", i(65), 0, 65, 1200, f(27.27), f(600), false, false),
		// plenty of cover: green
		row("line", "SNF2", "ALN_010", "74959-6SA0B.06", i(900), 0, 65, 1200, f(27.27), f(20000), false, false),
		// the slots carry the leads the windows compare against
		row("loader", "SNF2", "SMN_017", "74959-6SA0A.06", i(3000), 3600, 0, 3600, nil, f(1600.0), false, false),
		row("loader", "SNF2", "SMN_016", "74959-6SA0B.06", i(900), 1201, 0, 1200, nil, f(1600.0), false, false),
		// the part's slot: the lead every window of the part reads
		row("loader", "SNF2", "SMN_016", "74959-6SA0B.06", i(900), 1201, 0, 1200, nil, f(1600.0), false, false),
	}}
	// the slots carry the measured lead the windows' amber state compares against
	for i := range v.Rows {
		if v.Rows[i].Kind == "loader" {
			v.Rows[i].LeadSeconds = f(1600.0)
		}
	}
	dash := buildRunningDashboard(v, clock.Now().UTC(), nil)
	g := dash.Groups[0]
	states := map[string]string{}
	for _, w := range g.Windows {
		states[w.Node] = w.State
	}
	if states["ALN_001"] != "red" {
		t.Errorf("ALN_001 at its reorder point = %q, want red", states["ALN_001"])
	}
	if states["ALN_002"] != "amber" {
		t.Errorf("ALN_002 above the point inside the lead = %q, want amber", states["ALN_002"])
	}
	if states["ALN_010"] != "green" {
		t.Errorf("ALN_010 with cover = %q, want green", states["ALN_010"])
	}
}

// TestRunningDashboard_TheConfigFilters: the create form's overrides apply —
// a hidden line drops off the wall, a renamed line shows under its override,
// and the lines the config says nothing about show as they are.
func TestRunningDashboard_TheConfigFilters(t *testing.T) {
	t.Parallel()
	v := service.LoopView{Rows: []service.LoopRow{
		row("line", "SNF2", "ALN_001", "74959-6SA0A.06", i(3000), 0, 65, 3600, f(27.27), f(100000), false, false),
		row("line", "SNF1", "ALN_005", "74379-6SA0A.06", i(150), 0, 22, 216, f(81.8), f(40000), false, false),
	}}
	dash := buildRunningDashboard(v, clock.Now().UTC(), map[string]DashboardCellOverride{
		"SNF1": {Hide: true},
		"SNF2": {Name: "Nut Farm 2"},
	})
	if len(dash.Groups) != 1 {
		t.Fatalf("groups = %+v, want SNF2 only (SNF1 hidden)", dash.Groups)
	}
	if dash.Groups[0].Name != "Nut Farm 2" {
		t.Errorf("group name = %q, want the override's rename", dash.Groups[0].Name)
	}
}
