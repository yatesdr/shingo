package engine

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine/changeover"
	"shingoedge/release"
	"shingoedge/store/processes"
)

var updateRulesTable = flag.Bool("update-changeover-rules-table", false,
	"rewrite testdata/changeover-rules-table.golden.txt")

// TestChangeoverRules_Table runs every pair of swap types through the
// changeover preview (PreviewChangeoverPlan), one row per case, against the
// checked-in golden (regenerate with -update-changeover-rules-table for a named
// change). Every refused position names its style and field, or under rule 12
// the position handled twice (docs/changeover-rules.md). The rows are generated
// (rulesTableRows), then the normal swaps (rulesNormalRows) and the axes
// (rulesAxisRows), each on an Edge of its own. Columns that decide nothing:
//   - check: rule 12's findings over the whole plan (wholePlanFindings);
//   - end: whether each entering position is left the right kind of bin
//     (rulesEnd), and at a tool change's release each staging holding two
//     bins at once (rulesHeldAtOnce);
//   - spots: which step of rule 6 each held new bin's spot is (rulesSpots);
//   - alt: what the other reading of rule 7 plans (rulesAltTrip), not built.
//
// cost: 1,812 rows (1,120 of the product, 122 normal swaps, 570 on the axes),
// each planned on one SQLite Edge reseeded per row: about 8 s.
func TestChangeoverRules_Table(t *testing.T) {
	t.Parallel()
	rows := rulesTableRows()
	lines := make([]string, len(rows))
	eng := testEngine(t, testEngineDB(t))
	unnamed := 0
	for i, r := range rows {
		var refusals []string
		lines[i], refusals = r.line(t, eng)
		for _, msg := range refusals {
			// A rule 12 refusal names the position the plan handles twice or
			// leaves wrong; it lacks no field of either style.
			if strings.Contains(msg, "leaving style") || strings.Contains(msg, "entering style") ||
				strings.Contains(msg, "the plan handles it twice") || strings.Contains(msg, "the plan leaves it wrong") {
				continue
			}
			if unnamed++; unnamed <= 5 {
				t.Errorf("rule 13: %s: %q names no style and field", r.key(), msg)
			}
		}
	}
	if unnamed > 5 {
		t.Errorf("rule 13: ... and %d more refusals name no style and field", unnamed-5)
	}
	var flagged, ended, differs, errs int
	for _, l := range lines {
		if !strings.Contains(l, "\tcheck:ok\t") {
			flagged++
		}
		if rulesEndFlags(l) {
			ended++
		}
		if strings.Contains(l, "differs") {
			differs++
		}
		if strings.Contains(l, "ERROR(") || strings.Contains(l, "REFUSED") {
			errs++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# The changeover table (TestChangeoverRules_Table): %d rows; %d with a node in error or refused;\n", len(rows), errs)
	fmt.Fprintf(&b, "# rule 12 flags %d; the end check flags %d; the other rule 7 differs on %d.\n", flagged, ended, differs)
	b.WriteString("# role, shape, leaving>entering, leave-staged, enter-staged, bin type, whether each style's first claim\n")
	b.WriteString("# saves by its steady row, the plan, check:, spots:, alt:, end:\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	t.Logf("rows %d, in error or refused %d, rule 12 flags %d, the end check flags %d, other rule 7 differs %d",
		len(rows), errs, flagged, ended, differs)

	// The normal swap, each type with itself (rulesNormalRows), on an Edge of
	// its own.
	normal := rulesNormalRows()
	neng := testEngine(t, testEngineDB(t))
	var refused int
	nlines := make([]string, len(normal))
	for i, r := range normal {
		nlines[i] = r.line(t, neng)
		if strings.Contains(nlines[i], "\tREFUSED: ") {
			refused++
		}
	}
	fmt.Fprintf(&b, "# The normal swap (rulesNormalRows): %d rows; %d refused at REQUEST.\n", len(normal), refused)
	b.WriteString("# normal, role, type, staged, axis, whether the claim saves by its steady row (leave:) and by the save\n")
	b.WriteString("# (save:), the orders a REQUEST sends with every position holding a bin, and the count it expects\n")
	for _, l := range nlines {
		b.WriteString(l + "\n")
	}

	// The axes (rulesAxisRows), on an Edge of their own: the node list and the
	// bins copy they set never reach a product row.
	axes := rulesAxisRows()
	aeng := testEngine(t, testEngineDB(t))
	alines := make([]string, len(axes))
	var aflagged, aended, aknown, aerrs int
	for i, r := range axes {
		var refusals []string
		alines[i], refusals = r.line(t, aeng)
		for _, msg := range refusals {
			if strings.Contains(msg, "leaving style") || strings.Contains(msg, "entering style") ||
				strings.Contains(msg, "the plan handles it twice") || strings.Contains(msg, "the plan leaves it wrong") {
				continue
			}
			if unnamed++; unnamed <= 5 {
				t.Errorf("rule 13: %s: %q names no style and field", r.key(), msg)
			}
		}
		if !strings.Contains(alines[i], "\tcheck:ok\t") {
			aflagged++
		}
		if rulesEndFlags(alines[i]) {
			aended++
		}
		if strings.Contains(alines[i], "\tend:known:") {
			aknown++
		}
		if strings.Contains(alines[i], "ERROR(") || strings.Contains(alines[i], "REFUSED") {
			aerrs++
		}
	}
	fmt.Fprintf(&b, "# The axes (rulesAxisRows): %d rows; %d with a node in error or refused; rule 12 flags %d; "+
		"the end check flags %d (%d more known: two styles on one staging).\n", len(axes), aerrs, aflagged, aended, aknown)
	b.WriteString("# as the table's rows, the axis last in the key\n")
	for _, l := range alines {
		b.WriteString(l + "\n")
	}
	lines = append(append(lines, nlines...), alines...)
	got := []byte(b.String())
	path := filepath.Join("testdata", "changeover-rules-table.golden.txt")
	if *updateRulesTable {
		testutil.MustNoErr(t, os.WriteFile(path, got, 0o644), "")
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no %s (%v); regenerate with -update-changeover-rules-table", path, err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if bytes.Equal(want, got) {
		return
	}
	old := map[string]string{}
	for _, l := range strings.Split(string(want), "\n") {
		if k, _, ok := strings.Cut(l, "\tleave:"); ok && !strings.HasPrefix(l, "#") {
			old[k] = l
		}
	}
	shown := 0
	for _, l := range lines {
		k, _, _ := strings.Cut(l, "\tleave:")
		if old[k] == l || shown >= 20 {
			continue
		}
		shown++
		if old[k] == "" {
			t.Errorf("new row (no answer checked in):\n  %s", l)
		} else {
			t.Errorf("row moved:\n  was %s\n  now %s", old[k], l)
		}
	}
	t.Errorf("%s does not hold; regenerate with -update-changeover-rules-table only for a named change", path)
}

// rulesVariant is one swap type with a number of positions: its own, with its
// partner, or with its partner and second partner.
type rulesVariant struct {
	mode      protocol.SwapMode
	positions int
}

func (v rulesVariant) String() string {
	if v.positions == 2 {
		return string(v.mode) + "+pair"
	}
	return string(v.mode)
}

// rulesVariants is every configurable swap type, once per number of positions
// its steady row allows: a partner Required means two positions, Used one or
// two, anything else one.
func rulesVariants() []rulesVariant {
	var out []rulesVariant
	for _, m := range protocol.ConfigurableSwapModes() {
		row := flowspec.Steady(protocol.ClaimRoleConsume, m)
		allowed := func(f flowspec.Field) bool { return row[f] == flowspec.Required || row[f] == flowspec.Used }
		if row[flowspec.PairedCoreNode] != flowspec.Required {
			out = append(out, rulesVariant{m, 1})
		}
		if allowed(flowspec.PairedCoreNode) {
			out = append(out, rulesVariant{m, 2})
		}
	}
	return out
}

// rulesRow is one case of the table.
type rulesRow struct {
	role                   protocol.ClaimRole
	shape                  string
	leave, enter           rulesVariant
	leaveStaged, enterStgd bool
	otherBin               bool
	// axis is the row's axis beyond the product and arg its setting
	// (rulesAxisRows); both blank on a product row.
	axis, arg string
}

// The shapes: both styles' first positions on LINE; the entering style's on
// LINE2, apart; the entering style starting at the leaving style's second
// position (ahead); the entering style's second position at the leaving
// style's first (behind).
const (
	shapeSame   = "same-node"
	shapeApart  = "two-nodes"
	shapeAhead  = "ahead"
	shapeBehind = "behind"
)

func rulesTableRows() []rulesRow {
	var rows []rulesRow
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, shape := range []string{shapeSame, shapeApart, shapeAhead, shapeBehind} {
			for _, l := range rulesVariants() {
				for _, e := range rulesVariants() {
					if shape == shapeAhead && l.positions < 2 || shape == shapeBehind && e.positions < 2 {
						continue
					}
					for _, ls := range []bool{true, false} {
						for _, es := range []bool{true, false} {
							for _, ob := range []bool{false, true} {
								rows = append(rows, rulesRow{role, shape, l, e, ls, es, ob, "", ""})
							}
						}
					}
				}
			}
		}
	}
	return rows
}

func (r rulesRow) key() string {
	bt := "same-bin"
	if r.otherBin {
		bt = "other-bin"
	}
	key := fmt.Sprintf("%s\t%s\t%s>%s\tleave-staged=%v\tenter-staged=%v\t%s", r.role, r.shape, r.leave, r.enter,
		r.leaveStaged, r.enterStgd, bt)
	if r.axis != "" {
		key += "\taxis=" + r.axis + ":" + r.arg
	}
	return key
}

// The axes beyond the product (rulesAxisRows).
const (
	axisRole   = "role-change"    // arg: the entering style's role
	axisSource = "source"         // arg: spot or group, by Core's node list
	axisKept   = "kept"           // arg: spot (a spot of its own) or staging (its inbound staging)
	axisLeaveK = "leave-kept"     // arg: staging (the leaving style's inbound staging is its kept spot)
	axisSeat   = "seat"           // arg: empty (every position's carrier departed)
	axisMarks  = "marks"          // arg: all (the leaving style marks every position it may)
	axisEqual  = "equal-stagings" // arg: own (a 1-Robot Swap's two stagings one node) or twin
	// arg: leave or enter (that style's Index or Sequential claim keeps its spare
	// at its inbound staging and marks its positions; on enter the leaving style
	// marks its positions too)
	axisKeptMarks = "kept-marks"
)

// rulesAxisRows is the table's axes beyond its product, each
// crossed only with the swap types whose rule reads it, so the golden grows by
// rows and not by a factor:
//   - role-change: the entering style has the other role. Read by a
//     Sequential A/B pair's side holding an empty (sideHoldsAnEmpty) and an
//     Index press's reuse and shift (rules 2 and 9): those two leaving types
//     into every entering type, on the same positions, both staged.
//   - source: the entering style's source is one spot by Core's node list
//     (spot) or a group (group). Read by rule 6 when no staging answers: a
//     1-Robot or 2-Robot Swap leaving, staged or not, into every entering type
//     with no staging.
//   - kept: the entering style keeps a spare at a spot of its own (spot) or at
//     its inbound staging (staging). Read by every trip's fetch (refillPickup)
//     and by rule 6: every leaving type into every entering type, the same
//     positions, both staged; and a spot of its own on an entering 1-Robot or
//     2-Robot Swap with no staging, the leaving style staged or not, which the
//     save refuses (keep-staged needs a staging node).
//   - leave-kept: the leaving style's inbound staging is its own kept spot.
//     Read by rule 6's borrowing: a 1-Robot or 2-Robot Swap leaving, staged,
//     into every entering type with no staging; and keep-staged as the switch
//     on the inbound staging: every leaving type
//     into every entering type, the same positions, both staged.
//   - kept-marks: keep-staged on the inbound staging where a tool change also
//     holds the incoming carrier there (toolChangeStaging), on the two types
//     whose tool change the table plans with a staging of its own, Index and
//     Sequential: such a claim leaving into every entering
//     type, the entering style staged or not (leave); and entering from every
//     leaving type that marks its positions, both staged (enter).
//   - seat: every position's carrier departed (empty). The plan is the one for a
//     full line (Core leaves out what the floor has done): every leaving type
//     into every entering type, the same positions and apart (a swap and a
//     drop), both staged.
//   - marks: the leaving style marks every position it may for a tool change.
//     Read by the tool change (planClearingAction): every leaving type
//     into every entering type, the same positions, both staged.
//   - equal-stagings: a 1-Robot Swap leaving whose two stagings are one node
//     (own), or whose outbound staging is the entering style's inbound staging
//     (twin). Read by the 1-Robot trip's park: into every entering type, both
//     staged.
func rulesAxisRows() []rulesRow {
	var rows []rulesRow
	oneOrTwo := func(m protocol.SwapMode) bool {
		return m == protocol.SwapModeSingleRobot || m == protocol.SwapModeTwoRobot
	}
	indexOrSequential := func(m protocol.SwapMode) bool {
		return m == protocol.SwapModeTwoRobotPressIndex || m == protocol.SwapModeSequential
	}
	roles := []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce}
	other := map[protocol.ClaimRole]protocol.ClaimRole{
		protocol.ClaimRoleConsume: protocol.ClaimRoleProduce, protocol.ClaimRoleProduce: protocol.ClaimRoleConsume}
	for _, role := range roles {
		for _, l := range rulesVariants() {
			for _, e := range rulesVariants() {
				if l.mode == protocol.SwapModeTwoRobotPressIndex || l.mode == protocol.SwapModeSequential && l.positions == 2 {
					rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: true,
						enterStgd: true, axis: axisRole, arg: string(other[role])})
				}
				if oneOrTwo(l.mode) {
					for _, ls := range []bool{true, false} {
						for _, kind := range []string{"spot", "group"} {
							rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: ls,
								axis: axisSource, arg: kind})
						}
					}
					rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: true,
						axis: axisLeaveK, arg: "staging"})
				}
				for _, kept := range []string{"spot", "staging"} {
					rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: true,
						enterStgd: true, axis: axisKept, arg: kept})
				}
				// A kept spot on an entering 1-Robot or 2-Robot claim with no
				// staging (the save refuses it: keep-staged needs a staging node):
				// where rule 6 sends the wait.
				if oneOrTwo(e.mode) {
					for _, ls := range []bool{true, false} {
						rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: ls,
							axis: axisKept, arg: "spot"})
					}
				}
				for _, shape := range []string{shapeSame, shapeApart} {
					rows = append(rows, rulesRow{role: role, shape: shape, leave: l, enter: e, leaveStaged: true,
						enterStgd: true, axis: axisSeat, arg: "empty"})
				}
				rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: true,
					enterStgd: true, axis: axisMarks, arg: "all"})
				rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: true,
					enterStgd: true, axis: axisLeaveK, arg: "staging"})
				if indexOrSequential(l.mode) {
					for _, es := range []bool{true, false} {
						rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: true,
							enterStgd: es, axis: axisKeptMarks, arg: "leave"})
					}
				}
				if indexOrSequential(e.mode) {
					rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: true,
						enterStgd: true, axis: axisKeptMarks, arg: "enter"})
				}
				if l.mode == protocol.SwapModeSingleRobot {
					for _, eq := range []string{"own", "twin"} {
						rows = append(rows, rulesRow{role: role, shape: shapeSame, leave: l, enter: e, leaveStaged: true,
							enterStgd: true, axis: axisEqual, arg: eq})
					}
				}
			}
		}
	}
	return rows
}

// axisClaims is the row's claims with its axis applied: the entering style's
// role, its kept spot, the leaving style's kept spot, marks and stagings.
func (r rulesRow) axisClaims(leave, enter []domain.NodeClaim) ([]domain.NodeClaim, []domain.NodeClaim) {
	switch r.axis {
	case axisKept:
		for i := range enter {
			enter[i].KeepStagedNode = "KEEP_E_" + enter[i].CoreNodeName
			if r.arg == "staging" {
				enter[i].KeepStagedNode = enter[i].InboundStaging
			}
		}
	case axisLeaveK:
		for i := range leave {
			leave[i].KeepStagedNode = leave[i].InboundStaging
		}
	case axisMarks:
		for i := range leave {
			leave[i].ChangeoverEvacNodes = leave[i].ToolChangePositions()
		}
	case axisKeptMarks:
		kept := leave
		if r.arg == "enter" {
			kept = enter
			for i := range leave {
				leave[i].ChangeoverEvacNodes = leave[i].ToolChangePositions()
			}
		}
		for i := range kept {
			kept[i].KeepStagedNode = kept[i].InboundStaging
			kept[i].ChangeoverEvacNodes = kept[i].ToolChangePositions()
		}
	case axisEqual:
		switch r.arg {
		case "own":
			leave[0].OutboundStaging = leave[0].InboundStaging
		default:
			leave[0].OutboundStaging = enter[0].InboundStaging
		}
	}
	return leave, enter
}

// enterRole is the entering style's role: the row's, or on a role-change row
// its arg.
func (r rulesRow) enterRole() protocol.ClaimRole {
	if r.axis == axisRole {
		return protocol.ClaimRole(r.arg)
	}
	return r.role
}

// rowSeed is what a row sets on the Edge beyond rulesTableSeed: Core's node
// list (the source axis; cleared on every other row), the seats (the seat axis:
// every position's carrier departed), and Core's bins record as the row seats
// the line, as a plant's copy would answer: a bin on every position the row
// seats one on, none on every other (rulesLineRecord), and every kept spot's
// spare, since the preview reads every keep-staged spot. Every row pushes its
// own copy, so no row reads another's. It returns the line as the row seats it,
// for rule 12's check: a bin bound on each seated position, the carrier departed
// and the one answer empty on every other.
func (r rulesRow) rowSeed(t *testing.T, eng *Engine, leave, enter []domain.NodeClaim) func(string) NodeState {
	t.Helper()
	var nodes []protocol.NodeInfo
	if r.axis == axisSource {
		n := protocol.NodeInfo{Name: "SRC_PART-E"}
		if r.arg == "group" {
			n.NodeType = protocol.NodeClassNGRP
		}
		nodes = append(nodes, n)
	}
	var spots []protocol.NodeBinsRow
	for _, c := range append(append([]domain.NodeClaim{}, leave...), enter...) {
		if c.KeepStagedNode == "" {
			continue
		}
		// Its spare stands there: a full of its part on a consume line, an
		// empty on a produce one, on the bin type its part rides, named as
		// Core names every bin it holds.
		spare := protocol.NodeBinsRow{Node: c.KeepStagedNode, Occupied: true, BinTypeCode: "TOTE",
			BinID: int64(900 + len(spots))}
		if c.Role == protocol.ClaimRoleConsume {
			spare.PayloadCode = c.PayloadCode
		}
		spots = append(spots, spare)
	}
	empty := r.axis == axisSeat
	if empty {
		if _, err := eng.db.DB.Exec(`UPDATE process_node_runtime_states SET active_bin_id=NULL, lineside_source=?`,
			string(domain.CarrierDeparted)); err != nil {
			t.Fatalf("empty the seats: %v", err)
		}
	}
	line := rulesLineRecord(leave, enter, !empty)
	// A node list the row sets (the source axis's, or the seat axis's of the
	// positions alone, as it always set) names the line's positions, so the
	// copy answers for them, as a plant's does.
	if len(nodes) > 0 || empty {
		for _, row := range line {
			nodes = append(nodes, protocol.NodeInfo{Name: row.Node})
		}
	}
	eng.SetCoreNodes(nodes, false)
	eng.binWatchSource = eng.stationService.WatchedBinNodes
	eng.stationService.InvalidateBinNodes() // this row's claims and spots, not the last row's
	testutil.MustNoErr(t, pushBins(eng, append(line, spots...)...), "the row's bins read")
	// The record is live: the copy answers every position as the row seats it,
	// and START's node state reads that answer, so no row plans from a copy
	// that cannot answer.
	names := make([]string, 0, len(line))
	for _, row := range line {
		names = append(names, row.Node)
	}
	held, err := eng.binsForDecision(names...)
	testutil.MustNoErr(t, err, r.key()+": the row's bins record")
	state := eng.nodeStateAt(1)
	for _, row := range line {
		answer := coreRecordAt(held, row.Node)
		if answer == binUnanswered || (answer == binThere) != row.Occupied || state(row.Node).Empty != (answer == binNone) {
			t.Fatalf("%s: %s reads %v, empty %v at START; the row seats a bin there: %v",
				r.key(), row.Node, answer, state(row.Node).Empty, row.Occupied)
		}
	}
	seated := map[string]bool{}
	for _, row := range line {
		seated[row.Node] = row.Occupied
	}
	return func(n string) NodeState {
		bound, ok := seated[n]
		switch {
		case !ok:
			return NodeState{}
		case bound:
			return NodeState{Seat: SeatBin}
		}
		return NodeState{Seat: SeatEmpty, Empty: true}
	}
}

// rulesLineRecord is Core's bins record of the line as rulesTableSeed seats it:
// each position either style names once, in name order, holding the bin the
// seed binds there when it is a leaving style's position and the row seats the
// line (seated), else none.
func rulesLineRecord(leave, enter []domain.NodeClaim, seated bool) []protocol.NodeBinsRow {
	bound := map[string]bool{}
	for _, c := range leave {
		for _, p := range c.Positions() {
			bound[p] = seated
		}
	}
	at := map[string]bool{}
	for _, c := range append(append([]domain.NodeClaim{}, leave...), enter...) {
		for _, p := range c.Positions() {
			at[p] = true
		}
	}
	names := make([]string, 0, len(at))
	for p := range at {
		names = append(names, p)
	}
	sort.Strings(names)
	rows := make([]protocol.NodeBinsRow, 0, len(names))
	for i, p := range names {
		row := protocol.NodeBinsRow{Node: p, Occupied: bound[p]}
		if row.Occupied {
			row.BinID = int64(900001 + i) // the seed's node ids, in name order from 1
		}
		rows = append(rows, row)
	}
	return rows
}

// rulesLine is the positions of a row of the line, in order: LINE_A, LINE,
// LINE_B, LINE_C (index -1 to 2), or LINE2's for the apart shape.
func rulesLine(base string, from, n int) []string {
	names := map[int]string{-1: base + "_A", 0: base, 1: base + "_B", 2: base + "_C"}
	out := make([]string, n)
	for i := range out {
		out[i] = names[from+i]
	}
	return out
}

// claims is the two styles' claims: the leaving style (1) from LINE, the
// entering style (2) where the shape puts it.
func (r rulesRow) claims() (leave, enter []domain.NodeClaim) {
	base, from := "LINE", 0
	switch r.shape {
	case shapeApart:
		base = "LINE2"
	case shapeAhead:
		from = 1
	case shapeBehind:
		from = -1
	}
	return r.axisClaims(rulesClaims(1, r.leave, r.role, rulesLine("LINE", 0, r.leave.positions), "PART-L", r.leaveStaged),
		rulesClaims(2, r.enter, r.enterRole(), rulesLine(base, from, r.enter.positions), "PART-E", r.enterStgd))
}

// rulesClaims is one style's claims on its positions, in order: one claim, or
// for a type with two positions, one claim naming its partner when the type's
// one claim covers both (DependentPositions, the press index), else a claim per
// position, each naming the other. Staged sets the stagings the
// type's steady row does not forbid, named by the style (L or E) and the
// position; every claim names its source and destination by its part.
func rulesClaims(styleID int64, v rulesVariant, role protocol.ClaimRole, positions []string, part string, staged bool) []domain.NodeClaim {
	letter := map[int64]string{1: "L", 2: "E"}[styleID]
	row := flowspec.Steady(role, v.mode)
	mk := func(own, partner string) domain.NodeClaim {
		c := domain.NodeClaim{
			StyleID: styleID, CoreNodeName: own, Role: role, SwapMode: v.mode, PayloadCode: part,
			InboundSource: "SRC_" + part, OutboundDestination: "DST_" + part, PairedCoreNode: partner,
		}
		if staged && row[flowspec.InboundStaging] != flowspec.Forbidden {
			c.InboundStaging = "ISTG_" + letter + "_" + own
		}
		if staged && row[flowspec.OutboundStaging] != flowspec.Forbidden {
			c.OutboundStaging = "OSTG_" + letter + "_" + own
		}
		return c
	}
	if len(positions) == 1 {
		return []domain.NodeClaim{mk(positions[0], "")}
	}
	one := mk(positions[0], positions[1])
	if len(one.DependentPositions()) > 0 {
		return []domain.NodeClaim{one}
	}
	return []domain.NodeClaim{mk(positions[0], positions[1]), mk(positions[1], positions[0])}
}

// line plans the row and renders it: the key, whether each style's first claim
// saves by its steady row, the preview's answer, rule 12's count, rule 6's
// steps, the other rule 7 and the end check. refusals is every action error's
// message.
func (r rulesRow) line(t *testing.T, eng *Engine) (string, []string) {
	t.Helper()
	leave, enter := r.claims()
	otherType := "TOTE"
	if r.otherBin {
		otherType = "RACK"
	}
	rulesTableSeed(t, eng, leave, enter, [][2]string{{"PART-L", "TOTE"}, {"PART-E", otherType}})
	// The line as the seed leaves it: a bin on each leaving position, unless
	// the row's axis empties the seats, and Core's record saying the same.
	seats := r.rowSeed(t, eng, leave, enter)
	plan, err := eng.PreviewChangeoverPlan(1, 2)
	places := placesFor(leave, enter, domain.CoreNodeKinds{}).withLine(leave, enter, seats)
	check := "ok"
	var refusals []string
	if err == nil {
		if d := wholePlanFindings(plan, places); len(d) > 0 {
			check = strings.Join(d, "; ")
		}
		for _, a := range plan.Actions {
			if a.Err != nil {
				refusals = append(refusals, a.Err.Error())
			}
		}
	}
	end := rulesEnd(plan, err, leave, enter, places, rulesActivePull(eng, leave))
	if held := rulesHeldAtOnce(plan, err, leave, enter, places); held != "" {
		if end == "ok" {
			end = held
		} else {
			end += "; " + held
		}
	}
	return fmt.Sprintf("%s\tleave:%s\tenter:%s\t%s\tcheck:%s\tspots:%s\talt:%s\tend:%s", r.key(), rulesSaves(leave[0]),
		rulesSaves(enter[0]), rulesRender(plan, err), check, rulesSpots(plan, err, leave, enter),
		rulesAlt(plan, err, leave, enter), end), refusals
}

// rulesTableSeed makes the Edge hold one process (1) with the leaving style
// (1) running and the entering style (2), the claims given, a node row for
// every position either names, and each leaving position seated with a bin: with
// parts in it by a wired counter, but on the lower name of a produce Sequential
// pair, the parked one with neither pulling, which holds an empty.
// Whatever the previous row seeded is deleted first: one Edge serves every
// row, as the preview writes nothing. The seed is one transaction, so a row
// pays one commit, not one per statement.
func rulesTableSeed(t *testing.T, eng *Engine, leave, enter []domain.NodeClaim, binTypes [][2]string) {
	t.Helper()
	tx, err := eng.db.DB.Begin()
	testutil.MustNoErr(t, err, "begin the seed")
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(q, args...); err != nil {
			_ = tx.Rollback()
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tb := range []string{"process_node_runtime_states", "style_node_claims", "process_nodes", "styles", "line_counters", "processes"} {
		mustExec(`DELETE FROM ` + tb)
	}
	mustExec(`INSERT INTO processes (id, name, active_style_id, counter_enabled) VALUES (1, 'TABLE', 1, 1)`)
	mustExec(`INSERT INTO line_counters (process_id, point, plc_name, tag_name) VALUES (1, 1, 'PLC', 'CNT')`)
	mustExec(`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'LEAVE'), (2, 1, 'ENTER')`)
	nodes := map[string]bool{}
	for _, c := range append(append([]domain.NodeClaim{}, leave...), enter...) {
		for _, p := range c.Positions() {
			nodes[p] = true
		}
		rulesInsertClaim(t, tx, c)
	}
	names := make([]string, 0, len(nodes))
	for n := range nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, n := range names {
		mustExec(`INSERT INTO process_nodes (id, process_id, core_node_name, code, name, sequence, enabled)
			VALUES (?, 1, ?, ?, ?, ?, 1)`, i+1, n, n, n, i+1)
		// Every node's carrier has departed; the leaving style's positions are
		// seated with a bin below.
		mustExec(`INSERT INTO process_node_runtime_states (process_node_id, lineside_source) VALUES (?, ?)`,
			i+1, string(domain.CarrierDeparted))
	}
	for _, c := range leave {
		for _, p := range c.Positions() {
			parts := 10
			if partner := c.ABPartner(); partner != "" && c.Role == protocol.ClaimRoleProduce && p == min(c.CoreNodeName, partner) {
				parts = 0
			}
			mustExec(`UPDATE process_node_runtime_states SET active_bin_id=900000+process_node_id, lineside_source='',
				remaining_uop_cached=? WHERE process_node_id IN (SELECT id FROM process_nodes WHERE core_node_name=?)`, parts, p)
		}
	}
	testutil.MustNoErr(t, tx.Commit(), "commit the seed")
	eng.SetPayloadBinTypes(rulesCatalog(binTypes))
}

// rulesCatalog is Core's catalog from part, carrier pairs: a part is listed
// once for each carrier it rides.
func rulesCatalog(pairs [][2]string) []protocol.PayloadBinTypeInfo {
	var pbt []protocol.PayloadBinTypeInfo
	for _, p := range pairs {
		pbt = append(pbt, protocol.PayloadBinTypeInfo{PayloadCode: p[0], BinTypeCode: p[1]})
	}
	return pbt
}

// rulesInsertClaim writes one claim row as the table gives it, bypassing the
// save's rules on purpose: the table plans rows the save would refuse too, and
// says per row whether each would save (rulesSaves).
func rulesInsertClaim(t *testing.T, tx *sql.Tx, c domain.NodeClaim) {
	t.Helper()
	marks := "" // the store's form for no marks (marshalEvacNodes)
	if len(c.ChangeoverEvacNodes) > 0 {
		b, err := json.Marshal(c.ChangeoverEvacNodes)
		testutil.MustNoErr(t, err, "")
		marks = string(b)
	}
	if _, err := tx.Exec(`INSERT INTO style_node_claims (style_id, core_node_name, role, swap_mode, payload_code,
		inbound_source, outbound_destination, paired_core_node, inbound_staging,
		outbound_staging, keep_staged_node, changeover_evac_nodes, changeover_carryover_disposition)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.StyleID, c.CoreNodeName, string(c.Role), string(c.SwapMode), c.PayloadCode, c.InboundSource,
		c.OutboundDestination, c.PairedCoreNode, c.InboundStaging, c.OutboundStaging,
		c.KeepStagedNode, marks, string(c.ChangeoverCarryoverDisposition)); err != nil {
		t.Fatalf("claim %s: %v", c.CoreNodeName, err)
	}
}

// rulesSaves names the fields the claim lacks that its own steady row
// requires (flowspec.Steady): what a save refuses it for by that row alone. A
// type with no save rules of its own says so, rather than reading Steady's
// answer for it (the retired simple row) as its own.
func rulesSaves(c domain.NodeClaim) string {
	if !flowspec.HasSteadyRow(c.SwapMode) {
		return "no save rules"
	}
	var miss []string
	for f, need := range flowspec.Steady(c.Role, c.SwapMode) {
		if need == flowspec.Required && !domain.ClaimHas(&c, f) {
			miss = append(miss, string(f))
		}
	}
	sort.Strings(miss)
	if len(miss) == 0 {
		return "saves"
	}
	return "lacks " + strings.Join(miss, ",")
}

// rulesRender is the preview's answer on one line: the refusal, or each
// action's node, situation and legs (or its error).
func rulesRender(plan changeover.Plan, err error) string {
	if err != nil {
		return "REFUSED: " + err.Error()
	}
	if len(plan.Actions) == 0 {
		return "NO ACTIONS"
	}
	var out []string
	for _, a := range plan.Actions {
		x := a.CoreNodeName + " " + a.Situation + ": "
		if a.Err != nil {
			x += "ERROR(" + a.Err.Error() + ")"
		} else {
			x += fmt.Sprintf("%s supply=%s evac=%s next=%s", a.LogTag, rulesSpec(a.SupplyOrder), rulesSpec(a.EvacOrder), a.NextState)
			if a.ClearsAtStart {
				x += " clears-at-start"
			}
			if a.FollowOns > 0 {
				x += fmt.Sprintf(" follow-ons=%d", a.FollowOns)
			}
		}
		out = append(out, x)
	}
	return strings.Join(out, " | ")
}

func rulesSpec(o *changeover.OrderSpec) string {
	switch {
	case o == nil:
		return "-"
	case o.Retrieve != nil:
		r := o.Retrieve
		return fmt.Sprintf("retrieve(%s->%s stg=%q empty=%v)", r.SourceNode, r.DeliveryNode, r.StagingNode, r.RetrieveEmpty)
	case o.Complex != nil:
		var s []string
		for _, st := range o.Complex.Steps {
			x := st.Action + "@" + st.Node
			if st.Empty {
				x += "+empty"
			}
			if st.PayloadCode != "" {
				x += "{" + st.PayloadCode + "}"
			}
			if st.Purpose != "" {
				x += "(" + st.Purpose + ")"
			}
			s = append(s, x)
		}
		return "[" + strings.Join(s, " ") + "]"
	}
	return "?"
}

// rulesAlt is the alt column: at each swapped position (a swap whose two claims
// are the leaving and entering styles' at that position), the trip the other
// reading of rule 7 would plan, and "same" or "differs" against the trip the
// plan made (rulesTrip). An action whose legs carry a bin from one line
// position to another is the press's own motion (rule 9, not in this build)
// and is not compared.
func rulesAlt(plan changeover.Plan, err error, leave, enter []domain.NodeClaim) string {
	if err != nil {
		return "-"
	}
	isLine := func(n string) bool { return rulesClaimAt(leave, n) != nil || rulesClaimAt(enter, n) != nil }
	var out []string
	for _, a := range plan.Actions {
		if a.Situation != string(SituationSwap) {
			continue
		}
		from, to := rulesClaimAt(leave, a.CoreNodeName), rulesClaimAt(enter, a.CoreNodeName)
		if from == nil || to == nil {
			continue
		}
		if rulesPressMotion(a, isLine) {
			out = append(out, a.CoreNodeName+" press motion")
			continue
		}
		alt, made := rulesAltTrip(from, to, isLine), rulesTrip(a)
		verdict := "same"
		if alt != made {
			verdict = "differs: " + made + " -> " + alt
		}
		out = append(out, a.CoreNodeName+" "+verdict)
	}
	if len(out) == 0 {
		return "-"
	}
	return strings.Join(out, "; ")
}

// rulesPressMotion reports whether one of the action's orders picks a bin up
// at one line position and sets it down on another: an index pair, not a
// swap at one position.
func rulesPressMotion(a changeover.NodeAction, isLine func(string) bool) bool {
	for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
		if spec == nil || spec.Complex == nil {
			continue
		}
		held := ""
		for _, st := range spec.Complex.Steps {
			switch st.Action {
			case protocol.ActionPickup:
				held = st.Node
			case protocol.ActionDropoff:
				if held != "" && held != st.Node && isLine(held) && isLine(st.Node) {
					return true
				}
				held = ""
			}
		}
	}
	return false
}

// rulesSpots is the spots column: at each swapped position whose leaving style
// is a 1-Robot or 2-Robot Swap (the trips that hold the new bin at a spot or
// park the old one), which step of rule 6 the plan's spots are, read off its
// steps (rulesTrip) against the two claims: the entering style's own staging
// (in:own), its own No staging (in:own-no-staging), the leaving style's
// staging (in:borrowed), the source (in:source), fetched after the lift
// (in:after-lift); the park, the leaving style's (park:own) or the entering
// style's (park:borrowed); rule 8's direct trip (rule8).
func rulesSpots(plan changeover.Plan, err error, leave, enter []domain.NodeClaim) string {
	if err != nil {
		return "-"
	}
	var out []string
	for _, a := range plan.Actions {
		from, to := rulesClaimAt(leave, a.CoreNodeName), rulesClaimAt(enter, a.CoreNodeName)
		if a.Err != nil || a.Situation != string(SituationSwap) || from == nil || to == nil ||
			(from.SwapMode != protocol.SwapModeSingleRobot && from.SwapMode != protocol.SwapModeTwoRobot) {
			continue
		}
		in := func(node string) string {
			switch {
			case node == "":
				return "in:after-lift"
			case node == to.InboundStaging:
				return "in:own"
			case node == to.InboundSource && to.SwapMode == protocol.SwapModeTwoRobot && to.InboundStaging == "":
				return "in:own-no-staging"
			case node == from.InboundStaging:
				return "in:borrowed"
			case node == to.InboundSource:
				return "in:source"
			}
			return "in:" + node
		}
		trip := rulesTrip(a)
		var s string
		switch {
		case trip == "direct":
			s = "rule8"
		case strings.HasPrefix(trip, "2R wait@"):
			s = in(strings.TrimPrefix(trip, "2R wait@"))
		case strings.HasPrefix(trip, "1R park@"):
			park, staged, _ := strings.Cut(strings.TrimPrefix(trip, "1R park@"), " new@")
			s = in(staged)
			switch park {
			case from.OutboundStaging:
				s += " park:own"
			case to.OutboundStaging:
				s += " park:borrowed"
			default:
				s += " park:" + park
			}
		default:
			s = trip
		}
		out = append(out, a.CoreNodeName+" "+s)
	}
	if len(out) == 0 {
		return "-"
	}
	return strings.Join(out, "; ")
}

// rulesClaimAt is the style's claim at node: the one on node itself, else
// the one whose positions include it (a press's back position).
func rulesClaimAt(claims []domain.NodeClaim, node string) *domain.NodeClaim {
	for i := range claims {
		if claims[i].CoreNodeName == node {
			return &claims[i]
		}
	}
	for i := range claims {
		for _, p := range claims[i].Positions() {
			if p == node {
				return &claims[i]
			}
		}
	}
	return nil
}

// rulesAltTrip is the other reading of rule 7 at one swapped position, with
// rule 6's spots: the new bin's place is the entering style's inbound staging,
// else the leaving style's, else the entering style's source; the old bin's
// park is the leaving style's outbound staging, else the entering style's. A
// borrowed spot that is a line position of either style is no spot. Then: two
// robots when either style is a 2-Robot Swap and there is a place; else one
// robot with a staging for the new bin and a park for the old; else the
// direct trip.
func rulesAltTrip(from, to *domain.NodeClaim, isLine func(string) bool) string {
	first := func(names ...string) string {
		for _, n := range names {
			if n != "" && !isLine(n) {
				return n
			}
		}
		return ""
	}
	staging := first(to.InboundStaging, from.InboundStaging)
	place := first(staging, to.InboundSource)
	park := first(from.OutboundStaging, to.OutboundStaging)
	switch {
	case (from.SwapMode == protocol.SwapModeTwoRobot || to.SwapMode == protocol.SwapModeTwoRobot) && place != "":
		return "2R wait@" + place
	case staging != "" && park != "":
		return "1R park@" + park + " new@" + staging
	}
	return "direct"
}

// rulesTrip names the trip an action's legs make at its position, in the
// words rulesAltTrip answers in: "2R wait@X" for two robots, the supply
// holding at X; "1R park@P new@S" for one robot that parks the old bin at P
// and collects the new one it staged at S; "direct" for one robot that lifts
// the old bin, takes it away and fetches the new one; "ERR" for a node in
// error; anything else by its log tag.
func rulesTrip(a changeover.NodeAction) string {
	if a.Err != nil {
		return "ERR"
	}
	var orders [][]protocol.ComplexOrderStep
	for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
		if spec != nil && spec.Complex != nil {
			orders = append(orders, spec.Complex.Steps)
		}
	}
	pos := a.CoreNodeName
	switch len(orders) {
	case 2:
		for _, steps := range orders {
			if rulesSetsDownOn(steps, pos) && !rulesPicksUpAt(steps, pos) {
				for _, st := range steps {
					if st.Action == protocol.ActionWait {
						return "2R wait@" + st.Node
					}
				}
			}
		}
	case 1:
		steps := orders[0]
		lift := -1
		for i, st := range steps {
			if st.Action == protocol.ActionPickup && st.Node == pos {
				lift = i
				break
			}
		}
		if lift < 0 || !rulesSetsDownOn(steps[lift:], pos) {
			break
		}
		park, staged := "", ""
		for i, st := range steps {
			if st.Action != protocol.ActionDropoff || st.Node == pos || !rulesPicksUpAt(steps[i+1:], st.Node) {
				continue
			}
			if i > lift {
				park = st.Node
			} else {
				staged = st.Node
			}
		}
		if park != "" && staged != "" {
			return "1R park@" + park + " new@" + staged
		}
		if park == "" && staged == "" {
			return "direct"
		}
		return fmt.Sprintf("1R park@%s new@%s", park, staged)
	}
	return a.LogTag
}

func rulesSetsDownOn(steps []protocol.ComplexOrderStep, node string) bool {
	for _, st := range steps {
		if st.Action == protocol.ActionDropoff && st.Node == node {
			return true
		}
	}
	return false
}

func rulesPicksUpAt(steps []protocol.ComplexOrderStep, node string) bool {
	for _, st := range steps {
		if st.Action == protocol.ActionPickup && st.Node == node {
			return true
		}
	}
	return false
}

// rulesBin is a bin as the end column reads it (rulesEnd): its kind and the
// part it carries. The zero value is no bin. An unknown bin is one the plan's
// orders do not name, and its part says why.
type rulesBin struct {
	kind, part string
}

const (
	rulesBinEmpty   = "empty"   // a carrier with nothing in it, no part's
	rulesBinFull    = "full"    // a full of its part
	rulesBinPartial = "partial" // a produce position's bin, part filled with its part
	rulesBinUnknown = "unknown" // not named by the orders; part is why
)

func (b rulesBin) String() string {
	switch b.kind {
	case "":
		return "nothing"
	case rulesBinEmpty:
		return "an empty"
	case rulesBinUnknown:
		return "an unknown bin (" + b.part + ")"
	}
	return "a " + b.kind + " of " + b.part
}

// rulesEndFlags reports whether a rendered row's end column flags a position.
// A row recorded as known (rulesSharedStaging) flags nothing.
func rulesEndFlags(line string) bool {
	_, end, _ := strings.Cut(line, "\tend:")
	return end != "ok" && end != "-" && !strings.HasPrefix(end, "known:")
}

// rulesSharedStaging is a staging node two styles set a bin on at one
// position: the leaving style's outbound staging (where its one robot parks
// the old bin) that is the entering style's inbound staging (where the new bin
// waits). Each style saves; the changeover sets both bins down on the node.
// A plant that sets two styles onto one node owns that: the end check records
// it as known and nothing refuses it.
func rulesSharedStaging(leave, enter []domain.NodeClaim) string {
	for i := range leave {
		for j := range enter {
			if s := leave[i].OutboundStaging; s != "" && s == enter[j].InboundStaging {
				return s
			}
		}
	}
	return ""
}

// rulesEnd is the end column: on every position the entering style's claims
// stand on and want a bin on (standsOn and PayloadCode, as withLine reads them),
// whether the bin the plan leaves there is the right kind: an empty on a produce
// position, a full of the entering claim's part on a consume one. "ok" when
// every one is; else each wrong position, what it holds and what it wants; "-"
// when the preview refuses or an action errs (START places no order, rule 13).
// Rule 12 counts bins; this says which bin ends where, from the plan's orders
// (rulesEndBins) and the line at START (rulesStartBins). It checks the end state
// and no more: a step-by-step walk of whole orders false-alarms on every two-leg
// type (the 2-Robot pair, the Index pair), and leg order is Core's dispatch's.
func rulesEnd(plan changeover.Plan, err error, leave, enter []domain.NodeClaim, places changeoverPlaces,
	activePull map[string]bool) string {
	if err != nil {
		return "-"
	}
	for _, a := range plan.Actions {
		if a.Err != nil {
			return "-"
		}
	}
	end := rulesEndBins(plan, rulesStartBins(leave, places, activePull), places.line, leave, enter)
	var out []string
	seen := map[string]bool{}
	for i := range enter {
		c := &enter[i]
		if c.PayloadCode == "" {
			continue
		}
		want := rulesBin{kind: rulesBinFull, part: c.PayloadCode}
		if c.Role == protocol.ClaimRoleProduce {
			want = rulesBin{kind: rulesBinEmpty}
		}
		for _, pos := range standsOn(c) {
			if seen[pos] {
				continue
			}
			seen[pos] = true
			if got := end[pos]; got != want {
				out = append(out, fmt.Sprintf("%s holds %s, wants %s", pos, got, want))
			}
		}
	}
	if len(out) == 0 {
		return "ok"
	}
	sort.Strings(out)
	if s := rulesSharedStaging(leave, enter); s != "" {
		return "known: two styles on one staging, " + s + " (the plant owns it): " + strings.Join(out, "; ")
	}
	return strings.Join(out, "; ")
}

// rulesHeldAtOnce is the end column's one count of a moment: the Tooling done
// release. Every leg a tool change holds waits for that release, so at it, on
// each node no line position is where a hold waits, there stand at once every
// leg holding a carrier there (a Tooling done wait with a carrier on its deck)
// and every kept spare the row stands there (rowSeed) that no leg of the plan
// lifts. More than one is two bins on one node, said per node: "staging N holds
// 2 bins at the Tooling done release". "" when every such node holds at most
// one, the preview refuses or an action is in error. The holds are simultaneous
// by construction, so this is not the step-by-step walk rulesEnd leaves out.
func rulesHeldAtOnce(plan changeover.Plan, err error, leave, enter []domain.NodeClaim, places changeoverPlaces) string {
	if err != nil {
		return ""
	}
	held := map[string]int{}
	lifted := map[string]bool{}
	for _, a := range plan.Actions {
		if a.Err != nil {
			return ""
		}
		for _, o := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
			if o == nil || o.Complex == nil {
				continue
			}
			onDeck, holds := false, map[string]bool{}
			for _, st := range o.Complex.Steps {
				switch st.Action {
				case protocol.ActionPickup:
					onDeck = true
					// Core lifts the spare standing on the spot the fetch names.
					lifted[st.Node], lifted[st.SpareNode] = true, true
				case protocol.ActionDropoff:
					onDeck = false
				case protocol.ActionWait:
					if onDeck && st.Purpose == string(release.PurposeToolingDone) && !places.line[st.Node] {
						holds[st.Node] = true
					}
				}
			}
			for n := range holds {
				held[n]++
			}
		}
	}
	for _, c := range append(append([]domain.NodeClaim{}, leave...), enter...) {
		if spot := c.KeepStagedNode; spot != "" && held[spot] > 0 && !lifted[spot] {
			held[spot]++
		}
	}
	var out []string
	for n, k := range held {
		if k > 1 {
			out = append(out, fmt.Sprintf("staging %s holds %d bins at the Tooling done release", n, k))
		}
	}
	sort.Strings(out)
	return strings.Join(out, "; ")
}

// rulesStartBins is what stands on each line position at START, by the
// leaving claim that stands there (standsOn), on each position withLine reads
// a bin on (places.leaving: every one, unless the row's axis empties the
// seats). A position no leaving claim stands on holds nothing.
//
//   - A consume position holds a full of the leaving part, a press's back and
//     a Sequential pair's parked side included (a full standby).
//   - A produce position holds a partly filled bin of the leaving part, except
//     an Index Swap's back (DependentPositions), which holds an empty on deck,
//     and a Sequential pair's parked side, which holds an empty. The parked
//     side is resolveSequentialActivePull's over the snapshot the preview
//     reads (activePull, rulesActivePull).
//
// The layout restates each swap type's steady state, which no production code
// states as one fact: it is what the builders lift (swap.pressIndex, onDeckEmpty
// in buildSequentialPerPositionSwap, ApplySequentialReuseShortcut, binsRight),
// and it should change with them.
func rulesStartBins(leave []domain.NodeClaim, places changeoverPlaces, activePull map[string]bool) map[string]rulesBin {
	out := map[string]rulesBin{}
	for i := range leave {
		c := &leave[i]
		parked, _ := resolveSequentialActivePull(c, activePull)
		for _, pos := range standsOn(c) {
			if !places.leaving[pos] {
				continue
			}
			switch {
			case c.Role == protocol.ClaimRoleConsume:
				out[pos] = rulesBin{kind: rulesBinFull, part: c.PayloadCode}
			case slices.Contains(c.DependentPositions(), pos), c.ABPartner() != "" && pos == parked:
				out[pos] = rulesBin{kind: rulesBinEmpty}
			default:
				out[pos] = rulesBin{kind: rulesBinPartial, part: c.PayloadCode}
			}
		}
	}
	return out
}

// rulesEndBins is the bin each line position (line) ends with, read off the
// plan's orders with no model of their timing:
//
//   - a position an order sets a bin down on ends with that bin, the one the
//     order lifted last before the set-down. A lift at a node that is no line
//     position of either style is a fetched carrier: an Empty-flagged pickup
//     is an empty, else a full of the step's part, or of the order's, or, both
//     blank, of the part the order manager backfills (lookupPayloadMeta, which
//     resolves the claim target style first, orders.Manager.resolveClaimForNode):
//     the entering claim's at the action's position, else the leaving claim's.
//     A lift at a node the same order set a bin down on earlier is that bin (a
//     park, a relay through staging). A bin in the way (TakesClear) is none of
//     these: Core takes it home, wherever its set-down says. A lift at a line
//     position is the bin
//     that stood there at START (start), whatever the step's flags: a flag
//     filters the lift, it does not fill the bin. So every lift at a line
//     position is read as coming before any other order's set-down there, the
//     order rule 12's "set down on over its bin" presumes (a set-down on a
//     leaving position is sound when the plan lifts its bin). A retrieve (an
//     Add) sets down an empty when RetrieveEmpty, else a full of its part.
//   - a position lifted and not set down on ends with nothing;
//   - a position neither ends with what stood there at START.
//
// An order's own set-down that it lifts again counts as neither, as rule 12
// counts it (orderHandlings). Where the orders do not name the bin, it is an
// unknown one, saying why: a position set down on more than once (rule 12's
// double), one set down on over a bin the plan does not lift (rule 12's), a
// lift at a node the order set more than one bin down on before it, a position
// owed a follow-on (made after a lift, not in the plan).
func rulesEndBins(plan changeover.Plan, start map[string]rulesBin, line map[string]bool, leave, enter []domain.NodeClaim) map[string]rulesBin {
	unknown := func(why string) rulesBin { return rulesBin{kind: rulesBinUnknown, part: why} }
	setDowns := map[string][]rulesBin{}
	lifted, owed := map[string]bool{}, map[string]bool{}
	for _, a := range plan.Actions {
		for _, p := range a.FollowOnPositions {
			owed[p] = true
		}
		backfill := ""
		if c := rulesClaimAt(enter, a.CoreNodeName); c != nil {
			backfill = c.PayloadCode
		} else if c := rulesClaimAt(leave, a.CoreNodeName); c != nil {
			backfill = c.PayloadCode
		}
		full := func(parts ...string) rulesBin {
			for _, p := range append(parts, backfill) {
				if p != "" {
					return rulesBin{kind: rulesBinFull, part: p}
				}
			}
			return unknown("a full of no part")
		}
		for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
			switch {
			case spec == nil:
			case spec.Retrieve != nil:
				b := full(spec.Retrieve.PayloadCode)
				if spec.Retrieve.RetrieveEmpty {
					b = rulesBin{kind: rulesBinEmpty}
				}
				setDowns[spec.Retrieve.DeliveryNode] = append(setDowns[spec.Retrieve.DeliveryNode], b)
			case spec.Complex != nil:
				var held rulesBin
				parked := map[string][]rulesBin{} // this order's set-downs not lifted again, by node
				clears := false                   // the bin in hand is one Core takes home
				for _, st := range spec.Complex.Steps {
					switch here := parked[st.Node]; {
					case st.Takes == protocol.TakesClear || (clears && st.Action == protocol.ActionDropoff):
						clears = st.Takes == protocol.TakesClear
					case st.Action == protocol.ActionDropoff:
						parked[st.Node] = append(here, held)
						held = rulesBin{}
					case st.Action != protocol.ActionPickup:
					case len(here) == 1:
						held = here[0]
						delete(parked, st.Node)
					case len(here) > 1:
						held = unknown(fmt.Sprintf("its order set %d bins down on %s before lifting one", len(here), st.Node))
						for i := range here[1:] {
							here[i+1] = held
						}
						parked[st.Node] = here[1:]
					case line[st.Node]:
						held = start[st.Node]
						lifted[st.Node] = true
					case st.Empty:
						held = rulesBin{kind: rulesBinEmpty}
					default:
						held = full(st.PayloadCode, spec.Complex.PayloadCode)
					}
				}
				for node, bins := range parked {
					setDowns[node] = append(setDowns[node], bins...)
				}
			}
		}
	}
	out := map[string]rulesBin{}
	for p := range line {
		switch bins := setDowns[p]; {
		case owed[p]:
			out[p] = unknown("owed a follow-on, made after a lift")
		case len(bins) > 1:
			out[p] = unknown(fmt.Sprintf("set down on %d times", len(bins)))
		case len(bins) == 1 && start[p].kind != "" && !lifted[p]:
			out[p] = unknown("set down on over its bin")
		case len(bins) == 1:
			out[p] = bins[0]
		case lifted[p]:
			out[p] = rulesBin{}
		default:
			out[p] = start[p]
		}
	}
	return out
}

// rulesActivePull is the running side of each A/B line the preview reads
// (pullsOf over the leaving claims). The table's rows pull on both sides, a new
// row's default, so resolveSequentialActivePull takes its tie-break, the lower
// name parked.
func rulesActivePull(eng *Engine, leave []processes.NodeClaim) map[string]bool {
	return pullsOf(leave, eng.nodeStateAt(1))
}

// ── The rules, one pin each (docs/changeover-rules.md) ─────────────────────
//
// Each pin seeds the table's Edge (rulesTableSeed) with the two styles' claims
// it names and reads the changeover preview, the plan START orders from.

// rulesClaimsOn is rulesClaims with the variant's positions laid out from
// node (LINE, LINE_B, LINE_C).
func rulesClaimsOn(styleID int64, v rulesVariant, role protocol.ClaimRole, node, part string, staged bool) []domain.NodeClaim {
	return rulesClaims(styleID, v, role, rulesLine(node, 0, v.positions), part, staged)
}

// rulesPlan is the preview of a changeover from leave to enter on the table's
// Edge, both styles' parts on the same bin type.
func rulesPlan(t *testing.T, eng *Engine, leave, enter []domain.NodeClaim) changeover.Plan {
	t.Helper()
	rulesTableSeed(t, eng, leave, enter, [][2]string{{"PART-L", "TOTE"}, {"PART-E", "TOTE"}})
	plan, err := eng.PreviewChangeoverPlan(1, 2)
	testutil.MustNoErr(t, err, "preview")
	return plan
}

// rulesActionAt is the plan's action at node, failing the test when it has none.
func rulesActionAt(t *testing.T, plan changeover.Plan, node string) changeover.NodeAction {
	t.Helper()
	for _, a := range plan.Actions {
		if a.CoreNodeName == node {
			return a
		}
	}
	t.Fatalf("no action at %s in %s", node, rulesRender(plan, nil))
	return changeover.NodeAction{}
}

// rulesActionNodes is the nodes the plan acts at, in name order.
func rulesActionNodes(plan changeover.Plan) string {
	var out []string
	for _, a := range plan.Actions {
		out = append(out, a.CoreNodeName)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// rulesStanding makes Core's bins record on the table's Edge read a bin on
// each node named, of the bin type given (blank: the record names none), as a
// plant's copy answers; the planner reads the type through nodeStateAt.
func rulesStanding(t *testing.T, eng *Engine, types map[string]string) {
	t.Helper()
	rows := make([]protocol.NodeBinsRow, 0, len(types))
	for n, bt := range types {
		rows = append(rows, protocol.NodeBinsRow{Node: n, Occupied: true, BinTypeCode: bt})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Node < rows[j].Node })
	eng.SetCoreNodes(nil, false)
	eng.binWatchSource = eng.stationService.WatchedBinNodes
	eng.stationService.InvalidateBinNodes() // this seed's claims, not the last one's
	testutil.MustNoErr(t, pushBins(eng, rows...), "Core's bins record")
}

// rulesExpectLegs fails unless the action plans and its legs render as want
// (rulesSpec, supply then evac).
func rulesExpectLegs(t *testing.T, a changeover.NodeAction, rule, supply, evac string) {
	t.Helper()
	if a.Err != nil {
		t.Fatalf("%s: %s is in error (%v); want supply %s, evac %s", rule, a.CoreNodeName, a.Err, supply, evac)
	}
	if got := rulesSpec(a.SupplyOrder); got != supply {
		t.Errorf("%s: %s supply = %s\n  want %s", rule, a.CoreNodeName, got, supply)
	}
	if got := rulesSpec(a.EvacOrder); got != evac {
		t.Errorf("%s: %s evac = %s\n  want %s", rule, a.CoreNodeName, got, evac)
	}
}

// TestChangeoverRules_6_TheNewBinBorrowsTheLeavingStyleStaging: a staged
// 1-Robot Swap into a one-node Sequential A/B with no staging (both save). The
// entering style has no inbound staging, so the new bin waits at the leaving
// style's, and the one-robot swap parks the old bin at the leaving style's
// outbound staging: the 1-Robot trip, through the leaving style's spots.
func TestChangeoverRules_6_TheNewBinBorrowsTheLeavingStyleStaging(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		leave := rulesClaimsOn(1, rulesVariant{protocol.SwapModeSingleRobot, 1}, role, "LINE", "PART-L", true)
		enter := rulesClaimsOn(2, rulesVariant{protocol.SwapModeSequential, 1}, role, "LINE", "PART-E", false)
		fetch := "pickup@SRC_PART-E{PART-E}"
		if role == protocol.ClaimRoleProduce {
			fetch = "pickup@SRC_PART-E+empty{PART-E}"
		}
		rulesExpectLegs(t, rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE"), "rule 6, "+string(role), "-",
			"["+fetch+" dropoff@ISTG_L_LINE wait@LINE(ready) pickup@LINE dropoff@OSTG_L_LINE pickup@ISTG_L_LINE dropoff@LINE "+
				"pickup@OSTG_L_LINE dropoff@DST_PART-L]")
	}
}

// TestChangeoverRules_6_WithNoStagingTheNewBinWaitsAtItsSource: a 2-Robot
// Swap with No staging into an Index Swap with no staging, on one node. No
// style has an inbound staging and the entering style's source is one node,
// so Robot 1 waits under the new bin there and carries it in on the release;
// Robot 2 lifts the old bin to the leaving style's destination. A wait at the
// source is not an entering 2-Robot Swap's only.
func TestChangeoverRules_6_WithNoStagingTheNewBinWaitsAtItsSource(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	leave := rulesClaimsOn(1, rulesVariant{protocol.SwapModeTwoRobot, 1}, protocol.ClaimRoleConsume, "LINE", "PART-L", false)
	enter := rulesClaimsOn(2, rulesVariant{protocol.SwapModeTwoRobotPressIndex, 2}, protocol.ClaimRoleConsume, "LINE", "PART-E", false)
	rulesExpectLegs(t, rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE"), "rule 6",
		"[wait@SRC_PART-E(ready) pickup@SRC_PART-E{PART-E} dropoff@LINE]", "[wait@LINE(ready) pickup@LINE dropoff@DST_PART-L]")
}

// TestChangeoverRules_6_ABorrowedSpotIsNeverALinePositionOrAKeptSpot: the
// leaving 2-Robot Swap's inbound staging is not borrowed when it is a line
// position of the entering style, nor when it is the leaving style's own
// keep-staged spot (its spare stands there); the new bin then waits at the
// entering style's source.
func TestChangeoverRules_6_ABorrowedSpotIsNeverALinePositionOrAKeptSpot(t *testing.T) {
	t.Parallel()
	twoR := rulesVariant{protocol.SwapModeTwoRobot, 1}
	seq := rulesVariant{protocol.SwapModeSequential, 1}
	t.Run("a line position", func(t *testing.T) {
		eng := testEngine(t, testEngineDB(t))
		leave := rulesClaimsOn(1, twoR, protocol.ClaimRoleConsume, "LINE", "PART-L", false)
		leave[0].InboundStaging = "LINE2"
		enter := append(rulesClaimsOn(2, seq, protocol.ClaimRoleConsume, "LINE", "PART-E", false),
			rulesClaimsOn(2, seq, protocol.ClaimRoleConsume, "LINE2", "PART-E", false)...)
		rulesExpectLegs(t, rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE"), "rule 6",
			"[wait@SRC_PART-E(ready) pickup@SRC_PART-E{PART-E} dropoff@LINE]", "[wait@LINE(ready) pickup@LINE dropoff@DST_PART-L]")
	})
	t.Run("a kept spot", func(t *testing.T) {
		eng := testEngine(t, testEngineDB(t))
		leave := rulesClaimsOn(1, twoR, protocol.ClaimRoleConsume, "LINE", "PART-L", false)
		leave[0].InboundStaging, leave[0].KeepStagedNode = "SPOT", "SPOT"
		enter := rulesClaimsOn(2, seq, protocol.ClaimRoleConsume, "LINE", "PART-E", false)
		// Core's bins copy says what stands on the spot (nothing), as the
		// preview needs of every keep-staged spot.
		eng.binWatchSource = eng.stationService.WatchedBinNodes
		rulesTableSeed(t, eng, leave, enter, nil)
		testutil.MustNoErr(t, pushBins(eng, protocol.NodeBinsRow{Node: "SPOT"}), "the spot's read")
		rulesExpectLegs(t, rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE"), "rule 6",
			"[wait@SRC_PART-E(ready) pickup@SRC_PART-E{PART-E} dropoff@LINE]", "[wait@LINE(ready) pickup@LINE dropoff@DST_PART-L]")
	})
}

// TestChangeoverRules_6_AKeptSpotNeedsAStagingNode: a 2-Robot Swap that keeps
// a spare at a spot of its own and has no inbound staging has no place for the
// new bin: rule 6 never answers the kept spot for a blank staging, so REQUEST
// refuses it and a changeover into it is refused naming the entering style's
// inbound staging, whether or not the leaving style has a staging it could
// borrow.
func TestChangeoverRules_6_AKeptSpotNeedsAStagingNode(t *testing.T) {
	t.Parallel()
	twoR := rulesVariant{protocol.SwapModeTwoRobot, 1}
	kept := func(c []domain.NodeClaim) []domain.NodeClaim {
		c[0].KeepStagedNode = "KEEP_E_LINE"
		return c
	}
	t.Run("at REQUEST", func(t *testing.T) {
		c := kept(rulesClaimsOn(2, twoR, protocol.ClaimRoleConsume, "LINE", "PART-E", false))[0]
		_, err := BuildSwapDispatch(&processes.Node{Name: "LINE"}, &c)
		if err == nil || !strings.Contains(err.Error(), "two-robot swap has nowhere for the new bin to wait") {
			t.Fatalf("REQUEST: %v; want brief J's refusal", err)
		}
	})
	for _, staged := range []bool{true, false} {
		t.Run(fmt.Sprintf("at a changeover, the leaving style staged=%v", staged), func(t *testing.T) {
			eng := testEngine(t, testEngineDB(t))
			leave := rulesClaimsOn(1, twoR, protocol.ClaimRoleConsume, "LINE", "PART-L", staged)
			enter := kept(rulesClaimsOn(2, twoR, protocol.ClaimRoleConsume, "LINE", "PART-E", false))
			// Its spare stands on the spot, so the plan reads the spot (with
			// none standing it plans the claim without its spot).
			eng.binWatchSource = eng.stationService.WatchedBinNodes
			rulesTableSeed(t, eng, leave, enter, nil)
			testutil.MustNoErr(t, pushBins(eng, protocol.NodeBinsRow{Node: "KEEP_E_LINE", Occupied: true,
				BinTypeCode: "TOTE", PayloadCode: "PART-E"}), "the spare on its spot")
			a := rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE")
			if a.Err == nil || !strings.Contains(a.Err.Error(), "requires the entering style's Inbound staging") {
				t.Fatalf("changeover: %v; want a refusal naming the entering style's inbound staging: %+v", a.Err, a)
			}
		})
	}
}

// TestChangeoverRules_6_TheEnteringStylesOwnSetupComesFirst: a staged 2-Robot
// Swap into a 2-Robot Swap set to No staging, on one node. The entering style's
// own place is its source, where its Robot 1 waits under the new bin; the
// leaving style's staging is not borrowed while the entering style has a place
// of its own (rule 6, step 1).
func TestChangeoverRules_6_TheEnteringStylesOwnSetupComesFirst(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	twoR := rulesVariant{protocol.SwapModeTwoRobot, 1}
	leave := rulesClaimsOn(1, twoR, protocol.ClaimRoleConsume, "LINE", "PART-L", true)
	enter := rulesClaimsOn(2, twoR, protocol.ClaimRoleConsume, "LINE", "PART-E", false)
	rulesExpectLegs(t, rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE"), "rule 6",
		"[wait@SRC_PART-E(ready) pickup@SRC_PART-E{PART-E} dropoff@LINE]", "[wait@LINE(ready) pickup@LINE dropoff@DST_PART-L]")
}

// TestChangeoverRules_6_AOneRobotSwapWaitsAtTheLeavingStaging: a staged
// 1-Robot Swap into a 2-Robot Swap set to No staging, on one node. The
// entering style's source is its own place only for a swap with a robot to
// wait there; the 1-Robot swap has one robot, so the new bin is staged at the
// leaving style's inbound staging before the lift (rule 6, step 2), where it
// used to be fetched from the source after the lift.
func TestChangeoverRules_6_AOneRobotSwapWaitsAtTheLeavingStaging(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	leave := rulesClaimsOn(1, rulesVariant{protocol.SwapModeSingleRobot, 1}, protocol.ClaimRoleConsume, "LINE", "PART-L", true)
	enter := rulesClaimsOn(2, rulesVariant{protocol.SwapModeTwoRobot, 1}, protocol.ClaimRoleConsume, "LINE", "PART-E", false)
	rulesExpectLegs(t, rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE"), "rule 6", "-",
		"[pickup@SRC_PART-E{PART-E} dropoff@ISTG_L_LINE wait@LINE(ready) pickup@LINE dropoff@OSTG_L_LINE "+
			"pickup@ISTG_L_LINE dropoff@LINE pickup@OSTG_L_LINE dropoff@DST_PART-L]")
}

// TestChangeoverRules_13_ASetupThatCannotBeSavedIsRefusedByName: a 1-Robot
// Swap whose row lost its outbound staging after it was saved (a row written
// around the save) into a staged 1-Robot Swap. Its swap has nowhere of its own
// to park the old bin and no setup that saves lacks one, so it is not given
// another trip: the position is refused, naming the leaving style's outbound
// staging.
func TestChangeoverRules_13_ASetupThatCannotBeSavedIsRefusedByName(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	oneR := rulesVariant{protocol.SwapModeSingleRobot, 1}
	leave := rulesClaimsOn(1, oneR, protocol.ClaimRoleConsume, "LINE", "PART-L", true)
	leave[0].OutboundStaging = ""
	enter := rulesClaimsOn(2, oneR, protocol.ClaimRoleConsume, "LINE", "PART-E", true)
	a := rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE")
	if a.Err == nil || !strings.Contains(a.Err.Error(), "the leaving style's Outbound staging") {
		t.Errorf("rule 13: LINE plans %s / %s (err %v); want a refusal naming the leaving style's Outbound staging",
			rulesSpec(a.SupplyOrder), rulesSpec(a.EvacOrder), a.Err)
	}
}

// TestChangeoverRules_13_ATypeWithNoTripOfItsOwnIsRefusedByName: a position
// whose leaving claim is in a swap type the planner has no trip for (the
// retired "simple", a loader's manual_swap, or a name it does not know) is
// refused, naming the type; it is never planned as another type's trip.
func TestChangeoverRules_13_ATypeWithNoTripOfItsOwnIsRefusedByName(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{protocol.SwapModeSimple, protocol.SwapModeManualSwap, "a_fifth_type"} {
		eng := testEngine(t, testEngineDB(t))
		leave := rulesClaimsOn(1, rulesVariant{protocol.SwapModeSingleRobot, 1}, protocol.ClaimRoleConsume, "LINE", "PART-L", true)
		leave[0].SwapMode = mode
		enter := rulesClaimsOn(2, rulesVariant{protocol.SwapModeSingleRobot, 1}, protocol.ClaimRoleConsume, "LINE", "PART-E", true)
		a := rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE")
		if a.Err == nil || !strings.Contains(a.Err.Error(), string(mode)) {
			t.Errorf("%s: LINE plans %s / %s (err %v); want a refusal naming the type", mode,
				rulesSpec(a.SupplyOrder), rulesSpec(a.EvacOrder), a.Err)
		}
	}
}

// TestChangeoverRules_8_NoPlaceIsTheDirectTripAndSaysSo: a 2-Robot Swap with
// No staging into an Index Swap with no staging whose source is a group (Core's
// node list says so). No style has an inbound staging and a group is no place
// to wait, so one robot waits at the line, takes the old bin out, then fetches
// the new one from the group after the release; the preview says the line
// stands bare longer.
func TestChangeoverRules_8_NoPlaceIsTheDirectTripAndSaysSo(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	eng.SetCoreNodes([]protocol.NodeInfo{{Name: "MKT", NodeType: protocol.NodeClassNGRP}}, true)
	leave := rulesClaimsOn(1, rulesVariant{protocol.SwapModeTwoRobot, 1}, protocol.ClaimRoleConsume, "LINE", "PART-L", false)
	enter := rulesClaimsOn(2, rulesVariant{protocol.SwapModeTwoRobotPressIndex, 2}, protocol.ClaimRoleConsume, "LINE", "PART-E", false)
	enter[0].InboundSource = "MKT"
	a := rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE")
	rulesExpectLegs(t, a, "rule 8", "[wait@LINE(ready) pickup@LINE dropoff@DST_PART-L pickup@MKT{PART-E} dropoff@LINE]", "-")
	b, err := json.Marshal(changeover.ToPreviewAction(a))
	testutil.MustNoErr(t, err, "")
	var wire map[string]any
	testutil.MustNoErr(t, json.Unmarshal(b, &wire), "")
	if w, _ := wire["warning"].(string); !strings.Contains(w, "bare") {
		t.Errorf("rule 8: the preview's action carries warning %q, want one saying the line stands bare longer", w)
	}
}

// TestChangeoverRules_ToolChange_AMarkedPositionPlansWhereItsTripBorrows: a
// staged 1-Robot Swap that marks its position for a tool change, into a
// one-node Sequential A/B with no staging (both save). The tool change's trip
// holds the new bin at the leaving style's inbound staging, the entering style
// picking none (toolChangeStaging), so the position plans: lift at START, take
// the old bin out, fetch the new one and hold it at the staging until Tooling
// done.
func TestChangeoverRules_ToolChange_AMarkedPositionPlansWhereItsTripBorrows(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	leave := rulesClaimsOn(1, rulesVariant{protocol.SwapModeSingleRobot, 1}, protocol.ClaimRoleConsume, "LINE", "PART-L", true)
	leave[0].ChangeoverEvacNodes = []string{"LINE"}
	enter := rulesClaimsOn(2, rulesVariant{protocol.SwapModeSequential, 1}, protocol.ClaimRoleConsume, "LINE", "PART-E", false)
	a := rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE")
	rulesExpectLegs(t, a, "tool change",
		"[pickup@LINE dropoff@DST_PART-L pickup@SRC_PART-E{PART-E} wait@ISTG_L_LINE(tooling_done) dropoff@LINE]", "-")
	if !a.ClearsAtStart {
		t.Errorf("tool change: LINE's leg does not clear at START")
	}
}

// TestChangeoverRules_ToolChange_AMarkedPositionNeedsOnlyItsTripsFields: a
// staged 1-Robot Swap with no outbound staging that marks its position for a
// tool change, into a staged 1-Robot Swap. Only the ordinary 1-Robot trip parks
// the old bin at the outbound staging, and the planner never builds it for a
// marked position: the tool change's trip takes the old bin straight to the
// outbound destination, so the position plans.
func TestChangeoverRules_ToolChange_AMarkedPositionNeedsOnlyItsTripsFields(t *testing.T) {
	t.Parallel()
	leave, enter := rulesMarkedOneRobot(true)
	leave[0].OutboundStaging = ""
	a := rulesActionAt(t, rulesPlan(t, testEngine(t, testEngineDB(t)), leave, enter), "LINE")
	rulesExpectLegs(t, a, "tool change",
		"[pickup@LINE dropoff@DST_PART-L pickup@SRC_PART-E{PART-E} wait@ISTG_E_LINE(tooling_done) dropoff@LINE]", "-")
	if !a.ClearsAtStart {
		t.Errorf("tool change: LINE's trip does not clear at START")
	}
}

// rulesMarkedOneRobot is a 1-Robot Swap that marks LINE for a tool change into
// a 1-Robot Swap, both staged or neither.
func rulesMarkedOneRobot(staged bool) (leave, enter []domain.NodeClaim) {
	oneR := rulesVariant{protocol.SwapModeSingleRobot, 1}
	leave = rulesClaimsOn(1, oneR, protocol.ClaimRoleConsume, "LINE", "PART-L", staged)
	leave[0].ChangeoverEvacNodes = []string{"LINE"}
	return leave, rulesClaimsOn(2, oneR, protocol.ClaimRoleConsume, "LINE", "PART-E", staged)
}

// TestChangeoverRules_ToolChange_ItsTripIsRefusedForItsOwnFields: the tool
// change's trip is refused for its own fields, naming the tool change (rule
// 13): where the old bin goes, and a source to hold the new one at when no
// staging holds it.
func TestChangeoverRules_ToolChange_ItsTripIsRefusedForItsOwnFields(t *testing.T) {
	t.Parallel()
	noDestination, noDestinationEnter := rulesMarkedOneRobot(true)
	noDestination[0].OutboundDestination = ""
	noSource, noSourceEnter := rulesMarkedOneRobot(false)
	noSourceEnter[0].InboundSource = ""
	for _, tc := range []struct {
		name         string
		leave, enter []domain.NodeClaim
		side         flowspec.Side
		field        flowspec.Field
	}{
		{"no outbound destination", noDestination, noDestinationEnter, flowspec.SideFrom, flowspec.OutboundDestination},
		{"no staging and no source", noSource, noSourceEnter, flowspec.SideTo, flowspec.InboundSource},
	} {
		a := rulesActionAt(t, rulesPlan(t, testEngine(t, testEngineDB(t)), tc.leave, tc.enter), "LINE")
		var c *cannotPlanError
		if !errors.As(a.Err, &c) || c.Trip != "the tool change" || c.Side != tc.side || c.Field != tc.field {
			t.Errorf("tool change, %s: LINE plans %s / %s (err %v); want the tool change refused for the %s's %s",
				tc.name, rulesSpec(a.SupplyOrder), rulesSpec(a.EvacOrder), a.Err, styleWord(tc.side), flowspec.Label(tc.field))
		}
	}
}

// TestChangeoverRules_9_TheIndexShiftsOnlyIntoAnIndexOnItsPositions: an Index
// Swap leaving into a 1-Robot Swap on its front, same carrier type. The
// entering style is not an Index press on the same positions, so the press
// does not shift: its front is swapped by itself (the position's own trip) and
// its back, which the entering style does not use, is taken away. Each
// position is handled once (rule 12).
func TestChangeoverRules_9_TheIndexShiftsOnlyIntoAnIndexOnItsPositions(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		leave := rulesClaimsOn(1, rulesVariant{protocol.SwapModeTwoRobotPressIndex, 2}, role, "LINE", "PART-L", true)
		enter := rulesClaimsOn(2, rulesVariant{protocol.SwapModeSingleRobot, 1}, role, "LINE", "PART-E", true)
		plan := rulesPlan(t, eng, leave, enter)
		fetch := "pickup@SRC_PART-E{PART-E}"
		if role == protocol.ClaimRoleProduce {
			fetch = "pickup@SRC_PART-E+empty{PART-E}"
		}
		rulesExpectLegs(t, rulesActionAt(t, plan, "LINE"), "rule 9, "+string(role),
			"[wait@LINE(ready) pickup@LINE dropoff@DST_PART-L "+fetch+" dropoff@LINE]", "-")
		rulesExpectLegs(t, rulesActionAt(t, plan, "LINE_B"), "rule 9, "+string(role),
			"-", "[wait@LINE_B(ready) pickup@LINE_B dropoff@DST_PART-L]")
		if d := wholePlanFindings(plan, placesFor(leave, enter, domain.CoreNodeKinds{}).withLine(leave, enter, nil)); len(d) > 0 {
			t.Errorf("rule 9, %s: %v", role, d)
		}
	}
}

// TestChangeoverRules_9_TheIndexShiftsIntoAnIndexOnItsPositions: an Index Swap
// into an Index Swap on the same two positions, same carrier type, a produce
// press. Both styles are an Index press on the same positions and the empties
// it moves forward are right for the entering style, so the press shifts as
// its own swap does: Robot 2 moves the back's empty to the front, Robot 1
// clears the front and refills the back.
func TestChangeoverRules_9_TheIndexShiftsIntoAnIndexOnItsPositions(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	idx := rulesVariant{protocol.SwapModeTwoRobotPressIndex, 2}
	leave := rulesClaimsOn(1, idx, protocol.ClaimRoleProduce, "LINE", "PART-L", false)
	enter := rulesClaimsOn(2, idx, protocol.ClaimRoleProduce, "LINE", "PART-E", false)
	rulesExpectLegs(t, rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE"), "rule 9",
		"[wait@LINE_B(ready) pickup@LINE_B+empty{PART-E} dropoff@LINE]",
		"[wait@LINE(ready) pickup@LINE dropoff@DST_PART-L pickup@SRC_PART-E+empty{PART-E} dropoff@LINE_B]")
}

// TestChangeoverRules_9_AConsumePressChangingPartDoesNotShift: an Index Swap
// into an Index Swap on the same two positions, same carrier type, a consume
// press changing part. Its back holds a full of the leaving part, which is not
// right for the entering style, so the press does not shift: each position is
// swapped by itself, the old full to the leaving style's destination and a full
// of the entering part fetched.
func TestChangeoverRules_9_AConsumePressChangingPartDoesNotShift(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	idx := rulesVariant{protocol.SwapModeTwoRobotPressIndex, 2}
	leave := rulesClaimsOn(1, idx, protocol.ClaimRoleConsume, "LINE", "PART-L", false)
	enter := rulesClaimsOn(2, idx, protocol.ClaimRoleConsume, "LINE", "PART-E", false)
	plan := rulesPlan(t, eng, leave, enter)
	for _, pos := range []string{"LINE", "LINE_B"} {
		rulesExpectLegs(t, rulesActionAt(t, plan, pos), "rule 9, "+pos,
			"[wait@"+pos+"(ready) pickup@"+pos+" dropoff@DST_PART-L pickup@SRC_PART-E{PART-E} dropoff@"+pos+"]", "-")
	}
}

// TestChangeoverRules_2_APressBackTheOtherStyleUsesIsSwapped: a press's back
// that the other style's own claim stands on is one position, swapped once
// (rule 2): its bin is lifted and taken to the leaving style's destination
// (rule 3), and the entering style's bin is set down there (rule 4). Each
// plan is sound by rule 12. The three shapes the press positions once left
// bare or set down on over a bin: a 1-Robot Swap into a press one position
// behind it (its line is the press's back), a press into a 1-Robot Swap on
// its back, and a Sequential pair into a press on the same two nodes.
func TestChangeoverRules_2_APressBackTheOtherStyleUsesIsSwapped(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	idx := rulesVariant{protocol.SwapModeTwoRobotPressIndex, 2}
	single := rulesVariant{protocol.SwapModeSingleRobot, 1}
	seq := rulesVariant{protocol.SwapModeSequential, 2}
	role := protocol.ClaimRoleProduce
	for _, c := range []struct {
		name         string
		leave, enter []domain.NodeClaim
		back         string
	}{
		{"a 1-Robot Swap into a press behind it", rulesClaimsOn(1, single, role, "LINE", "PART-L", true),
			rulesClaims(2, idx, role, rulesLine("LINE", -1, 2), "PART-E", false), "LINE"},
		{"a press into a 1-Robot Swap on its back", rulesClaimsOn(1, idx, role, "LINE", "PART-L", false),
			rulesClaims(2, single, role, rulesLine("LINE", 1, 1), "PART-E", true), "LINE_B"},
		{"a Sequential pair into a press on its two nodes", rulesClaimsOn(1, seq, role, "LINE", "PART-L", false),
			rulesClaimsOn(2, idx, role, "LINE", "PART-E", false), "LINE_B"},
	} {
		plan := rulesPlan(t, eng, c.leave, c.enter)
		a := rulesActionAt(t, plan, c.back)
		if a.Err != nil {
			t.Fatalf("rule 2, %s: %s is in error: %v", c.name, c.back, a.Err)
		}
		legs := rulesSpec(a.SupplyOrder) + " " + rulesSpec(a.EvacOrder)
		for _, want := range []string{"pickup@" + c.back + " dropoff@DST_PART-L", "pickup@SRC_PART-E", "dropoff@" + c.back + "]"} {
			if !strings.Contains(legs, want) {
				t.Errorf("rule 2, %s: %s plans %s; want %q", c.name, c.back, legs, want)
			}
		}
		if d := wholePlanFindings(plan, placesFor(c.leave, c.enter, domain.CoreNodeKinds{}).withLine(c.leave, c.enter, nil)); len(d) > 0 {
			t.Errorf("rule 2, %s: rule 12 finds %v in %s", c.name, d, rulesRender(plan, nil))
		}
	}
}

// TestChangeoverRules_9_AShiftAsksWhetherTheEnteringPartRidesTheBinStanding:
// an Index Swap into an Index Swap on the same two positions, a produce press
// with an empty on each. The press shifts only when the entering part may ride
// the empty the shift moves forward, the back's, by Core's rule over Core's
// catalog (ridesStanding): of the type Core's record names there, or, where it
// names none, of every carrier the leaving part rides. A part with no carrier
// rows rides anything. Else each position is swapped by itself.
func TestChangeoverRules_9_AShiftAsksWhetherTheEnteringPartRidesTheBinStanding(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	idx := rulesVariant{protocol.SwapModeTwoRobotPressIndex, 2}
	leave := rulesClaimsOn(1, idx, protocol.ClaimRoleProduce, "LINE", "PART-L", false)
	enter := rulesClaimsOn(2, idx, protocol.ClaimRoleProduce, "LINE", "PART-E", false)
	const shifts, split = "LINE", "LINE LINE_B"
	twoForTheEntering := [][2]string{{"PART-L", "TOTE"}, {"PART-E", "RACK"}, {"PART-E", "TOTE"}}
	twoForTheLeaving := [][2]string{{"PART-L", "RACK"}, {"PART-L", "TOTE"}, {"PART-E", "RACK"}}
	for _, c := range []struct {
		name        string
		catalog     [][2]string
		front, back string // the types Core's record names on the positions; blank names none
		want        string
	}{
		{"the entering part rides two carriers, the back's its second", twoForTheEntering, "TOTE", "TOTE", shifts},
		{"the leaving part rides two, the back's one the entering part does not", twoForTheLeaving, "TOTE", "TOTE", split},
		{"the leaving part rides two, the back's one the entering part rides too", twoForTheLeaving, "TOTE", "RACK", shifts},
		{"one carrier each, the same, a bin of another at the back", [][2]string{{"PART-L", "TOTE"}, {"PART-E", "TOTE"}},
			"TOTE", "RACK", split},
		{"the leaving part has no carrier rows, the entering part may not ride the back's",
			[][2]string{{"PART-E", "RACK"}}, "RACK", "TOTE", split},
		{"no type named: the entering part rides every carrier the leaving part does", twoForTheEntering, "", "", shifts},
		{"no type named: the leaving part rides one the entering part does not", twoForTheLeaving, "", "", split},
		{"no type named, and neither part has carrier rows", nil, "", "", shifts},
	} {
		rulesTableSeed(t, eng, leave, enter, c.catalog)
		rulesStanding(t, eng, map[string]string{"LINE": c.front, "LINE_B": c.back})
		plan, err := eng.PreviewChangeoverPlan(1, 2)
		testutil.MustNoErr(t, err, c.name)
		if got := rulesActionNodes(plan); got != c.want {
			t.Errorf("rule 9, %s: actions at %q, want %q: %s", c.name, got, c.want, rulesRender(plan, nil))
		}
	}
}

// TestChangeoverRules_2_ASharedBackStaysOnlyWhenTheEnteringPartRidesItsBin: an
// Index Swap into an Index Swap whose front moves on (LINE to LINE_C) and
// whose back (LINE_B) both use, a produce press. The back's empty, which Core's
// record names TOTE (the leaving part's carrier), stays when the entering part
// may ride it by Core's rule (ridesStanding); else it is swapped.
func TestChangeoverRules_2_ASharedBackStaysOnlyWhenTheEnteringPartRidesItsBin(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	idx := rulesVariant{protocol.SwapModeTwoRobotPressIndex, 2}
	leave := rulesClaimsOn(1, idx, protocol.ClaimRoleProduce, "LINE", "PART-L", false)
	enter := rulesClaimsOn(2, idx, protocol.ClaimRoleProduce, "LINE", "PART-E", false)
	enter[0].CoreNodeName = "LINE_C"
	for _, c := range []struct {
		name   string
		enters [][2]string
		want   string
	}{
		{"the entering part rides TOTE among two", [][2]string{{"PART-E", "RACK"}, {"PART-E", "TOTE"}}, "LINE LINE_C"},
		{"the entering part rides RACK alone", [][2]string{{"PART-E", "RACK"}}, "LINE LINE_B LINE_C"},
	} {
		rulesTableSeed(t, eng, leave, enter, append([][2]string{{"PART-L", "TOTE"}}, c.enters...))
		rulesStanding(t, eng, map[string]string{"LINE": "TOTE", "LINE_B": "TOTE"})
		plan, err := eng.PreviewChangeoverPlan(1, 2)
		testutil.MustNoErr(t, err, c.name)
		if got := rulesActionNodes(plan); got != c.want {
			t.Errorf("rule 2, %s: actions at %q, want %q: %s", c.name, got, c.want, rulesRender(plan, nil))
		}
	}
}

// TestChangeoverRules_12_APlanThatLeavesAPositionWrongIsRefused: rule 12's
// omissions, each over a plan of hand-built diffs the planner would not make
// today (it plans every position either style names; the table holds that):
//   - a position the entering style wants a bin on that the plan lifts and sets
//     nothing down on is left bare, and the action that lifts it is refused;
//   - a set-down on a position whose bin the plan does not lift is refused;
//   - a bare position no action handles gets an action of its own in error,
//     so START still refuses (rule 13).
//
// Each names the position. A plan of one position (no reading of the line, as
// a Retry plans) is checked for no omission.
func TestChangeoverRules_12_APlanThatLeavesAPositionWrongIsRefused(t *testing.T) {
	t.Parallel()
	n1, n2 := fullSwapClaim("N1", "PART-A", protocol.ClaimRoleConsume), fullSwapClaim("N2", "PART-B", protocol.ClaimRoleConsume)
	nodes := []processes.Node{{ID: 1, Name: "N1", CoreNodeName: "N1"}, {ID: 2, Name: "N2", CoreNodeName: "N2"}}
	for _, c := range []struct {
		name       string
		from, to   []processes.NodeClaim
		diffs      []ChangeoverNodeDiff
		node, says string
	}{
		{"lifted and left bare", []processes.NodeClaim{n1}, []processes.NodeClaim{fullSwapClaim("N1", "PART-B", protocol.ClaimRoleConsume)},
			[]ChangeoverNodeDiff{{CoreNodeName: "N1", Situation: SituationDrop, FromClaim: &n1}}, "N1", "left bare"},
		{"set down on over its bin", []processes.NodeClaim{n1}, []processes.NodeClaim{fullSwapClaim("N1", "PART-B", protocol.ClaimRoleConsume)},
			[]ChangeoverNodeDiff{{CoreNodeName: "N1", Situation: SituationAdd, ToClaim: &n1}}, "N1", "set down on over its bin"},
		{"bare and handled by no action", nil, []processes.NodeClaim{n2}, nil, "N2", "left bare"},
	} {
		places := placesFor(c.from, c.to, domain.CoreNodeKinds{})
		// N2 is bare by Core's record; N1 is unsure, so a bin.
		bare := func(n string) NodeState { return NodeState{Empty: n == "N2"} }
		plan := BuildChangeoverPlan(c.diffs, nodes, false, nil, toolingChangeover{}, places.withLine(c.from, c.to, bare))
		refused := false
		for _, a := range plan.Actions {
			if a.CoreNodeName == c.node && a.Err != nil && strings.Contains(a.Err.Error(), "node "+c.node) &&
				strings.Contains(a.Err.Error(), c.says) {
				refused = true
			}
		}
		if !refused {
			t.Errorf("rule 12, %s: %s; want an action at %s refused, saying %q", c.name, rulesRender(plan, nil), c.node, c.says)
		}
		for _, a := range BuildChangeoverPlan(c.diffs, nodes, false, nil, toolingChangeover{}, places).Actions {
			if a.Err != nil {
				t.Errorf("rule 12, %s, with no reading of the line: %s refused (%v), want no omission checked", c.name,
					a.CoreNodeName, a.Err)
			}
		}
	}
}

// TestChangeoverRules_12_APlanThatHandlesAPositionTwiceIsRefused: two actions
// that both lift one line position (a swap and a drop of the same position)
// break rule 12, so each is refused, naming the position, and START would
// place no order (rule 13).
func TestChangeoverRules_12_APlanThatHandlesAPositionTwiceIsRefused(t *testing.T) {
	t.Parallel()
	from := fullSwapClaim("N1", "PART-A", protocol.ClaimRoleConsume)
	to := fullSwapClaim("N1", "PART-B", protocol.ClaimRoleConsume)
	diffs := []ChangeoverNodeDiff{
		{CoreNodeName: "N1", Situation: SituationSwap, FromClaim: &from, ToClaim: &to},
		{CoreNodeName: "N1", Situation: SituationDrop, FromClaim: &from},
	}
	places := placesFor([]processes.NodeClaim{from}, []processes.NodeClaim{to}, domain.CoreNodeKinds{})
	plan := BuildChangeoverPlan(diffs, []processes.Node{{ID: 1, Name: "N1", CoreNodeName: "N1"}}, false, nil,
		toolingChangeover{}, places)
	for _, a := range plan.Actions {
		if a.Err == nil || !strings.Contains(a.Err.Error(), "N1") || !strings.Contains(a.Err.Error(), "twice") {
			t.Errorf("rule 12: %s %s plans %s / %s (err %v); want a refusal saying N1 is handled twice",
				a.CoreNodeName, a.Situation, rulesSpec(a.SupplyOrder), rulesSpec(a.EvacOrder), a.Err)
		}
	}
}

// ── The normal swap ──────────────────────────────────────────────────────

// rulesNormalRow is one normal swap: one style's claim swapped with itself at
// REQUEST, every position of its cell holding a bin and nothing coming, the
// Swap release (requestSwapSent: the role's planner and applier, read back as
// the orders sent). The claim is the table's (rulesClaims, its first claim), on
// LINE; axis and arg vary one field beyond staged.
type rulesNormalRow struct {
	role      protocol.ClaimRole
	v         rulesVariant
	staged    bool
	axis, arg string
}

// rulesNormalRows is every configurable swap type with itself, by role and
// staged or not, and the axes each type's normal swap reads:
//   - source:blank, every type: the door builds a pickup with no node and Core
//     picks the bin; a direct trip needs a source;
//   - source:spot, source:group and source:lane, a 1-Robot or 2-Robot Swap
//     with no staging: where the new bin waits reads the source when no
//     staging answers, and Core's node list says whether it is one spot, a
//     group (a place to wait) or a lane (none);
//   - kept:spot, every type, and kept:staging where it is staged: a spare
//     standing on the spot, which changes nothing REQUEST sends;
//   - refill:flip and refill:robot3, the Index Swap: who brings the refill;
//   - equal-stagings:own, a staged 1-Robot Swap whose two stagings are one node;
//   - destination:blank, every type staged, and partner:blank, the Index Swap:
//     the door's refusals, in the words REQUEST and the save preview show;
//   - staging:in-only and staging:out-only, a 1-Robot Swap with one of its two
//     stagings: where the new bin waits with no inbound staging of its own;
//   - after them, a type with no swap of its own (type:simple, type:manual_swap,
//     type:blank, type:a_fifth_type), a staged 2-Robot Swap's claim with its type
//     replaced: what REQUEST does with a row no door has an arm for.
func rulesNormalRows() []rulesNormalRow {
	var rows []rulesNormalRow
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, v := range rulesVariants() {
			oneOrTwo := v.mode == protocol.SwapModeSingleRobot || v.mode == protocol.SwapModeTwoRobot
			for _, staged := range []bool{true, false} {
				add := func(axis, arg string) { rows = append(rows, rulesNormalRow{role, v, staged, axis, arg}) }
				add("", "")
				add(axisSource, "blank")
				if oneOrTwo && !staged {
					add(axisSource, "spot")
					add(axisSource, "group")
					add(axisSource, "lane")
				}
				add(axisKept, "spot")
				if staged {
					add(axisKept, "staging")
				}
				// Keep-staged on the staging a tool change holds the incoming
				// carrier at, with the claim's positions marked.
				if staged && (v.mode == protocol.SwapModeTwoRobotPressIndex || v.mode == protocol.SwapModeSequential) {
					add(axisKeptMarks, "staging")
				}
				if v.mode == protocol.SwapModeTwoRobotPressIndex {
					add("refill", "flip")
					add("refill", "robot3")
				}
				if v.mode == protocol.SwapModeSingleRobot && staged {
					add(axisEqual, "own")
				}
				if staged {
					add("destination", "blank")
				}
				if v.mode == protocol.SwapModeTwoRobotPressIndex && staged {
					add("partner", "blank")
				}
				if v.mode == protocol.SwapModeSingleRobot && staged {
					add("staging", "in-only")
					add("staging", "out-only")
				}
			}
		}
		twoR := rulesVariant{protocol.SwapModeTwoRobot, 1}
		for _, typ := range []string{"simple", "manual_swap", "blank", "a_fifth_type"} {
			rows = append(rows, rulesNormalRow{role, twoR, true, "type", typ})
		}
	}
	return rows
}

func (r rulesNormalRow) key() string {
	key := fmt.Sprintf("normal\t%s\t%s\tstaged=%v", r.role, r.v, r.staged)
	if r.axis != "" {
		key += "\taxis=" + r.axis + ":" + r.arg
	}
	return key
}

// claim is the row's claim with its axis applied.
func (r rulesNormalRow) claim() domain.NodeClaim {
	c := rulesClaims(1, r.v, r.role, rulesLine("LINE", 0, r.v.positions), "PART-L", r.staged)[0]
	switch r.axis + ":" + r.arg {
	case axisSource + ":blank":
		c.InboundSource = ""
	case axisKept + ":spot":
		c.KeepStagedNode = "KEEP_L_LINE"
	case axisKept + ":staging":
		c.KeepStagedNode = c.InboundStaging
	case axisKeptMarks + ":staging":
		c.KeepStagedNode = c.InboundStaging
		c.ChangeoverEvacNodes = c.ToolChangePositions()
	case "refill:flip":
		c.RefillBy = protocol.RefillByIndexRobot
	case "refill:robot3":
		c.RefillBy = protocol.RefillByOwnRobot
	case axisEqual + ":own":
		c.OutboundStaging = c.InboundStaging
	case "destination:blank":
		c.OutboundDestination = ""
	case "partner:blank":
		c.PairedCoreNode = ""
	case "staging:in-only":
		c.OutboundStaging = ""
	case "staging:out-only":
		c.InboundStaging = ""
	case "type:blank":
		c.SwapMode = ""
	}
	if r.axis == "type" && r.arg != "blank" {
		c.SwapMode = protocol.SwapMode(r.arg)
	}
	return c
}

// line is the row rendered: its key, whether the claim saves by its steady row
// (leave:) and by the save itself (save:, rulesSaveVerdict), and the orders a
// REQUEST sends, or its refusal.
func (r rulesNormalRow) line(t *testing.T, eng *Engine) string {
	t.Helper()
	var nodes []protocol.NodeInfo
	if r.axis == axisSource && r.arg != "blank" {
		n := protocol.NodeInfo{Name: "SRC_PART-L"}
		switch r.arg {
		case "group":
			n.NodeType = protocol.NodeClassNGRP
		case "lane":
			n.NodeType = protocol.NodeClassLANE
		}
		nodes = append(nodes, n)
	}
	eng.SetCoreNodes(nodes, false)
	c := r.claim()
	sent := requestSwapSent(t, eng, &c)
	return fmt.Sprintf("%s\tleave:%s\tsave:%s\t%s", r.key(), rulesSaves(c), rulesSaveVerdict(t, eng, c), rulesSentRender(sent))
}

// rulesSaveVerdict is what the save says of the claim: the first refusal of
// the API's rules (domain.ValidateNodeClaim) or of the store's
// (UpsertClaimChecked with this Edge's copy of Core's node list, in a
// transaction rolled back), or "ok".
func rulesSaveVerdict(t *testing.T, eng *Engine, c domain.NodeClaim) string {
	t.Helper()
	in := domain.InputFromClaim(c)
	for _, f := range domain.ValidateNodeClaim(in, domain.ClaimNodeContext{}) {
		if f.Severity == domain.SeverityError {
			return f.Message
		}
	}
	tx, err := eng.db.DB.Begin()
	testutil.MustNoErr(t, err, "begin the save")
	defer func() { _ = tx.Rollback() }()
	if _, _, err := processes.UpsertClaimChecked(tx, eng.CoreNodeKinds(), in); err != nil {
		return err.Error()
	}
	return "ok"
}

// rulesSentRender is a normal swap's orders on one line: each order's leg, its
// part, delivery node, auto-confirm, sibling and steps (rulesSpec's words, a
// wait with its purpose), and the count the demand episode expects; or the
// refusal.
func rulesSentRender(s swapSent) string {
	if s.Err != "" {
		return "REFUSED: " + s.Err
	}
	var out []string
	for _, o := range s.Orders {
		x := fmt.Sprintf("%s %s pay=%v dn=%s ac=%v sib=%s ", o.Leg, strings.TrimPrefix(o.MsgType, "order."),
			o.Sent["payload_code"], o.DeliveryNode, o.AutoConfirm, o.Sibling)
		steps, _ := o.Sent["steps"].([]any)
		if steps == nil {
			x += fmt.Sprintf("move(%v->%v)", o.Sent["source_node"], o.Sent["delivery_node"])
		} else {
			var parts []string
			for _, st := range steps {
				m, _ := st.(map[string]any)
				node, _ := m["node"].(string)
				p := fmt.Sprintf("%v@%s", m["action"], node)
				if e, _ := m["empty"].(bool); e {
					p += "+empty"
				}
				if pc, _ := m["payload_code"].(string); pc != "" {
					p += "{" + pc + "}"
				}
				if w, _ := m["purpose"].(string); w != "" {
					p += "(" + w + ")"
				}
				parts = append(parts, p)
			}
			x += "[" + strings.Join(parts, " ") + "]"
		}
		out = append(out, x)
	}
	if len(out) == 0 {
		out = append(out, "NO ORDERS")
	}
	return strings.Join(out, " | ") + fmt.Sprintf(" count=%d", s.OrderCount)
}
