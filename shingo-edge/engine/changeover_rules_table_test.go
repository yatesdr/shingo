package engine

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

var updateRulesTable = flag.Bool("update-changeover-rules-table", false,
	"rewrite testdata/changeover-rules-table.golden.txt")

// TestChangeoverRules_Table is every pair of swap types through the changeover
// preview (PreviewChangeoverPlan, the plan START orders from), one row per
// case, with today's answer checked in. It asserts that the golden holds:
// a row whose plan moves fails the test, and is regenerated only for a named
// change (-update-changeover-rules-table). It also asserts that every position
// the planner refuses names its style and its field (rule 13), or, refused
// under rule 12, the position the plan handles twice.
//
// THE ROWS ARE GENERATED, NOT LISTED. Each configurable swap type
// (protocol.ConfigurableSwapModes) is taken once per number of positions its
// own steady row allows (rulesVariants: the partner and the second partner,
// Required or Used), so a fifth type gets its rows, in both directions against
// every other type, with nobody adding them; until its answers are checked in,
// the golden does not hold and the test says which rows are new. Each pair is
// crossed with the role; the shape (the two styles on the same positions, on
// positions apart, or the entering style one position ahead of or behind the
// leaving one, where either has more than one position); each style with or
// without staging (the stagings its steady row does not forbid); and the same
// or another bin type.
//
// Each row also carries three columns that decide nothing:
//   - check: rule 12's findings over the whole plan (wholePlanFindings): the
//     positions lifted twice or set down on twice, left bare, or set down on
//     over their bin;
//   - spots: at each swapped position whose trip holds the new bin somewhere,
//     which step of rule 6 the plan's spot is (rulesSpots), for the report's
//     "every step earns its place";
//   - alt: what the other reading of rule 7 would plan at each swapped position
//     ("two robots when either style swaps with two and there is a place to
//     wait, else one robot with parks, else the direct trip"), computed from
//     the claims and not built (rulesAltTrip), and whether it differs from
//     the plan made.
//
// The node state is the usual start of a changeover: each position the
// leaving style's claims name holds a bin, every other node is empty. Bin
// types come from SetPayloadBinTypes; no keep-staged spot is set.
//
// cost: 1,728 rows, each planned through the preview on one SQLite Edge
// reseeded per row (about 9 ms a row).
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
	var flagged, differs, errs int
	for _, l := range lines {
		if !strings.Contains(l, "\tcheck:ok\t") {
			flagged++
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
	fmt.Fprintf(&b, "# rule 12 flags %d; the other rule 7 differs on %d.\n", flagged, differs)
	b.WriteString("# role, shape, leaving>entering, leave-staged, enter-staged, bin type, whether each style's first claim\n")
	b.WriteString("# saves by its steady row, the plan, check:, spots:, alt:\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	t.Logf("rows %d, in error or refused %d, rule 12 flags %d, other rule 7 differs %d", len(rows), errs, flagged, differs)
	got := []byte(b.String())
	path := filepath.Join("testdata", "changeover-rules-table.golden.txt")
	if *updateRulesTable {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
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
								rows = append(rows, rulesRow{role, shape, l, e, ls, es, ob})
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
	return fmt.Sprintf("%s\t%s\t%s>%s\tleave-staged=%v\tenter-staged=%v\t%s", r.role, r.shape, r.leave, r.enter,
		r.leaveStaged, r.enterStgd, bt)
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
	return rulesClaims(1, r.leave, r.role, rulesLine("LINE", 0, r.leave.positions), "PART-L", r.leaveStaged),
		rulesClaims(2, r.enter, r.role, rulesLine(base, from, r.enter.positions), "PART-E", r.enterStgd)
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
// steps and the other rule 7. refusals is every action error's message.
func (r rulesRow) line(t *testing.T, eng *Engine) (string, []string) {
	t.Helper()
	leave, enter := r.claims()
	otherType := "TOTE"
	if r.otherBin {
		otherType = "RACK"
	}
	rulesTableSeed(t, eng, leave, enter, [][2]string{{"PART-L", "TOTE"}, {"PART-E", otherType}})
	plan, err := eng.PreviewChangeoverPlan(1, 2)
	// The line as the seed leaves it: a bin on each leaving position.
	places := placesFor(leave, enter, domain.CoreNodeKinds{}).withLine(leave, enter, func(string) NodeState {
		return NodeState{}
	})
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
	return fmt.Sprintf("%s\tleave:%s\tenter:%s\t%s\tcheck:%s\tspots:%s\talt:%s", r.key(), rulesSaves(leave[0]),
		rulesSaves(enter[0]), rulesRender(plan, err), check, rulesSpots(plan, err, leave, enter),
		rulesAlt(plan, err, leave, enter)), refusals
}

// rulesTableSeed makes the Edge hold one process (1) with the leaving style
// (1) running and the entering style (2), the claims given, a node row for
// every position either names, and each leaving position seated with a bin.
// Whatever the previous row seeded is deleted first: one Edge serves every
// row, as the preview writes nothing. The seed is one transaction, so a row
// pays one commit, not one per statement.
func rulesTableSeed(t *testing.T, eng *Engine, leave, enter []domain.NodeClaim, binTypes [][2]string) {
	t.Helper()
	tx, err := eng.db.DB.Begin()
	if err != nil {
		t.Fatalf("begin the seed: %v", err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(q, args...); err != nil {
			_ = tx.Rollback()
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tb := range []string{"process_node_runtime_states", "style_node_claims", "process_nodes", "styles", "processes"} {
		mustExec(`DELETE FROM ` + tb)
	}
	mustExec(`INSERT INTO processes (id, name, active_style_id) VALUES (1, 'TABLE', 1)`)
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
			mustExec(`UPDATE process_node_runtime_states SET active_bin_id=900000+process_node_id, lineside_source=''
				WHERE process_node_id IN (SELECT id FROM process_nodes WHERE core_node_name=?)`, p)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit the seed: %v", err)
	}
	var pbt []protocol.PayloadBinTypeInfo
	for _, p := range binTypes {
		pbt = append(pbt, protocol.PayloadBinTypeInfo{PayloadCode: p[0], BinTypeCode: p[1]})
	}
	eng.SetPayloadBinTypes(pbt)
}

// rulesInsertClaim writes one claim row as the table gives it, bypassing the
// save's rules on purpose: the table plans rows the save would refuse too, and
// says per row whether each would save (rulesSaves).
func rulesInsertClaim(t *testing.T, tx *sql.Tx, c domain.NodeClaim) {
	t.Helper()
	marks := "" // the store's form for no marks (marshalEvacNodes)
	if len(c.ChangeoverEvacNodes) > 0 {
		b, err := json.Marshal(c.ChangeoverEvacNodes)
		if err != nil {
			t.Fatal(err)
		}
		marks = string(b)
	}
	if _, err := tx.Exec(`INSERT INTO style_node_claims (style_id, core_node_name, role, swap_mode, payload_code,
		inbound_source, outbound_destination, paired_core_node, inbound_staging,
		outbound_staging, keep_staged_node, changeover_evac_nodes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.StyleID, c.CoreNodeName, string(c.Role), string(c.SwapMode), c.PayloadCode, c.InboundSource,
		c.OutboundDestination, c.PairedCoreNode, c.InboundStaging, c.OutboundStaging,
		c.KeepStagedNode, marks); err != nil {
		t.Fatalf("claim %s: %v", c.CoreNodeName, err)
	}
}

// rulesSaves names the fields the claim lacks that its own steady row
// requires (flowspec.Steady): what a save refuses it for by that row alone.
func rulesSaves(c domain.NodeClaim) string {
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
// action's node, situation and legs (or its error). The J-study's rendering.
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
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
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
			"["+fetch+" dropoff@ISTG_L_LINE wait@LINE pickup@LINE dropoff@OSTG_L_LINE pickup@ISTG_L_LINE dropoff@LINE "+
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
		"[wait@SRC_PART-E pickup@SRC_PART-E{PART-E} dropoff@LINE]", "[wait@LINE pickup@LINE dropoff@DST_PART-L]")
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
			"[wait@SRC_PART-E pickup@SRC_PART-E{PART-E} dropoff@LINE]", "[wait@LINE pickup@LINE dropoff@DST_PART-L]")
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
			"[wait@SRC_PART-E pickup@SRC_PART-E{PART-E} dropoff@LINE]", "[wait@LINE pickup@LINE dropoff@DST_PART-L]")
	})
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
		"[wait@SRC_PART-E pickup@SRC_PART-E{PART-E} dropoff@LINE]", "[wait@LINE pickup@LINE dropoff@DST_PART-L]")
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
		"[pickup@SRC_PART-E{PART-E} dropoff@ISTG_L_LINE wait@LINE pickup@LINE dropoff@OSTG_L_LINE "+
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
	rulesExpectLegs(t, a, "rule 8", "[wait@LINE pickup@LINE dropoff@DST_PART-L pickup@MKT{PART-E} dropoff@LINE]", "-")
	b, err := json.Marshal(changeover.ToPreviewAction(a))
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	if w, _ := wire["warning"].(string); !strings.Contains(w, "bare") {
		t.Errorf("rule 8: the preview's action carries warning %q, want one saying the line stands bare longer", w)
	}
}

// TestChangeoverRules_ToolChange_AMarkedPositionPlansWhereItsTripBorrows: a
// staged 1-Robot Swap that marks its position for a tool change, into a
// one-node Sequential A/B with no staging (both save). The 1-Robot trip under
// the tool change borrows the leaving style's staging (rule 6), so the
// position plans, and the tool change gives it its one leg in place of the
// trip: lift at START, take the old bin out, fetch the new one and hold it at
// the staging until Tooling done. A marked position whose ordinary trip could
// not be planned was left in error until rule 6 borrowed the staging.
func TestChangeoverRules_ToolChange_AMarkedPositionPlansWhereItsTripBorrows(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	leave := rulesClaimsOn(1, rulesVariant{protocol.SwapModeSingleRobot, 1}, protocol.ClaimRoleConsume, "LINE", "PART-L", true)
	leave[0].ChangeoverEvacNodes = []string{"LINE"}
	enter := rulesClaimsOn(2, rulesVariant{protocol.SwapModeSequential, 1}, protocol.ClaimRoleConsume, "LINE", "PART-E", false)
	a := rulesActionAt(t, rulesPlan(t, eng, leave, enter), "LINE")
	rulesExpectLegs(t, a, "tool change",
		"[pickup@LINE dropoff@DST_PART-L pickup@SRC_PART-E{PART-E} wait@ISTG_L_LINE dropoff@LINE]", "-")
	if !a.ClearsAtStart {
		t.Errorf("tool change: LINE's leg does not clear at START")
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
			"[wait@LINE pickup@LINE dropoff@DST_PART-L "+fetch+" dropoff@LINE]", "-")
		rulesExpectLegs(t, rulesActionAt(t, plan, "LINE_B"), "rule 9, "+string(role),
			"-", "[wait@LINE_B pickup@LINE_B dropoff@DST_PART-L]")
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
		"[wait@LINE_B pickup@LINE_B+empty dropoff@LINE]",
		"[wait@LINE pickup@LINE dropoff@DST_PART-L pickup@SRC_PART-E+empty{PART-E} dropoff@LINE_B]")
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
			"[wait@"+pos+" pickup@"+pos+" dropoff@DST_PART-L pickup@SRC_PART-E{PART-E} dropoff@"+pos+"]", "-")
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
		plan := BuildChangeoverPlan(c.diffs, nodes, false, nil, toolingChangeover{}, places.withLine(c.from, c.to, nil))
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
