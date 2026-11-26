package engine

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine/changeover"
	"shingoedge/store"
)

var updateRulesTable = flag.Bool("update-changeover-rules-table", false,
	"rewrite testdata/changeover-rules-table.golden.txt")

// TestChangeoverRules_Table is every pair of swap types through the changeover
// preview (PreviewChangeoverPlan, the plan START orders from), one row per
// case, with today's answer checked in. It asserts that the golden holds:
// a row whose plan moves fails the test, and is regenerated only for a named
// change (-update-changeover-rules-table).
//
// THE ROWS ARE GENERATED, NOT LISTED. Each configurable swap type
// (protocol.ConfigurableSwapModes) is taken once per geometry its own steady
// row allows (rulesVariants: one position, a position with its partner, or
// both), so a fifth type gets its rows, in both directions against every other
// type, with nobody adding them; until its answers are checked in, the golden
// does not hold and the test says which rows are new. Each pair is crossed with
// the role, the two styles on one node or on two, each style with or without
// staging, and the same or another bin type.
//
// Each row also carries two columns that decide nothing:
//   - check: rule 12's count over the whole plan (wholePlanDoubles), the
//     positions lifted twice or set down on twice; a count, not a failure;
//   - alt: what the other reading of rule 7 would plan at each traded position
//     ("two robots when either style swaps with two and there is a place to
//     wait, else one robot with parks, else the direct trip"), computed from
//     the claims and not built (rulesAltTrip), and whether it differs from
//     the plan made.
//
// The node state is the usual start of a changeover: each position the
// leaving style's claims name holds a bin, every other node is empty. Bin
// types come from SetPayloadBinTypes; no keep-staged spot is set.
//
// Brief K, K1 (2026-11-26): the J-study's table made standing. Its rows at
// 14d57b79 are the study's, byte for byte, on the rows both have.
func TestChangeoverRules_Table(t *testing.T) {
	t.Parallel()
	rows := rulesTableRows()
	lines := make([]string, len(rows))
	eng := testEngine(t, testEngineDB(t))
	for i, r := range rows {
		lines[i] = r.line(t, eng)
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
	b.WriteString("# role, shape, leaving>entering, leave-staged, enter-staged, bin type, whether each claim saves by its\n")
	b.WriteString("# steady row, the plan, check:, alt:\n")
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

// rulesVariant is one swap type in one geometry: its own position only, or
// with its partner position.
type rulesVariant struct {
	mode   protocol.SwapMode
	paired bool
}

func (v rulesVariant) String() string {
	if v.paired {
		return string(v.mode) + "+pair"
	}
	return string(v.mode)
}

// rulesVariants is every configurable swap type, once per geometry its steady
// row allows: a partner position Required is paired only, Used is both, and
// anything else is one position.
func rulesVariants() []rulesVariant {
	var out []rulesVariant
	for _, m := range protocol.ConfigurableSwapModes() {
		switch flowspec.Steady(protocol.ClaimRoleConsume, m)[flowspec.PairedCoreNode] {
		case flowspec.Required:
			out = append(out, rulesVariant{m, true})
		case flowspec.Used:
			out = append(out, rulesVariant{m, false}, rulesVariant{m, true})
		default:
			out = append(out, rulesVariant{m, false})
		}
	}
	return out
}

// rulesRow is one case of the table.
type rulesRow struct {
	role                   protocol.ClaimRole
	twoNodes               bool
	leave, enter           rulesVariant
	leaveStaged, enterStgd bool
	otherBin               bool
}

func rulesTableRows() []rulesRow {
	var rows []rulesRow
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, two := range []bool{false, true} {
			for _, l := range rulesVariants() {
				for _, e := range rulesVariants() {
					for _, ls := range []bool{true, false} {
						for _, es := range []bool{true, false} {
							for _, ob := range []bool{false, true} {
								rows = append(rows, rulesRow{role, two, l, e, ls, es, ob})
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
	shape, bt := "same-node", "same-bin"
	if r.twoNodes {
		shape = "two-nodes"
	}
	if r.otherBin {
		bt = "other-bin"
	}
	return fmt.Sprintf("%s\t%s\t%s>%s\tleave-staged=%v\tenter-staged=%v\t%s", r.role, shape, r.leave, r.enter,
		r.leaveStaged, r.enterStgd, bt)
}

// claims is the two styles' claims: the leaving style (1) on LINE, the
// entering style (2) on LINE, or on LINE2 for the two-nodes shape.
func (r rulesRow) claims() (leave, enter []domain.NodeClaim) {
	enterNode := "LINE"
	if r.twoNodes {
		enterNode = "LINE2"
	}
	return rulesClaims(1, r.leave, r.role, "LINE", "PART-L", r.leaveStaged),
		rulesClaims(2, r.enter, r.role, enterNode, "PART-E", r.enterStgd)
}

// rulesClaims is one style's claims on node: one claim, or for a paired type
// its partner position too, named node_B. A type whose one claim covers both
// positions (DependentPositions, the press index) gets one claim; any other
// paired type gets a claim per position, each naming the other. Staged sets
// both stagings; every claim names its source and destination by its part.
func rulesClaims(styleID int64, v rulesVariant, role protocol.ClaimRole, node, part string, staged bool) []domain.NodeClaim {
	mk := func(own, partner string) domain.NodeClaim {
		c := domain.NodeClaim{
			StyleID: styleID, CoreNodeName: own, Role: role, SwapMode: v.mode, PayloadCode: part,
			InboundSource: "SRC_" + part, OutboundDestination: "DST_" + part, PairedCoreNode: partner,
		}
		if staged {
			c.InboundStaging, c.OutboundStaging = "ISTG_"+own, "OSTG_"+own
		}
		return c
	}
	if !v.paired {
		return []domain.NodeClaim{mk(node, "")}
	}
	one := mk(node, node+"_B")
	if len(one.DependentPositions()) > 0 {
		return []domain.NodeClaim{one}
	}
	return []domain.NodeClaim{one, mk(node+"_B", node)}
}

// line plans the row and renders it: the key, whether each style's first claim
// saves by its steady row, the preview's answer, rule 12's count and the
// other rule 7.
func (r rulesRow) line(t *testing.T, eng *Engine) string {
	t.Helper()
	leave, enter := r.claims()
	otherType := "TOTE"
	if r.otherBin {
		otherType = "RACK"
	}
	rulesTableSeed(t, eng, leave, enter, [][2]string{{"PART-L", "TOTE"}, {"PART-E", otherType}})
	plan, err := eng.PreviewChangeoverPlan(1, 2)
	var positions []string
	for _, c := range append(append([]domain.NodeClaim{}, leave...), enter...) {
		positions = append(positions, c.Positions()...)
	}
	check := "ok"
	if err == nil {
		if d := wholePlanDoubles(plan, positions); len(d) > 0 {
			check = strings.Join(d, "; ")
		}
	}
	return fmt.Sprintf("%s\tleave:%s\tenter:%s\t%s\tcheck:%s\talt:%s", r.key(), rulesSaves(leave[0]), rulesSaves(enter[0]),
		rulesRender(plan, err), check, rulesAlt(plan, err, leave, enter))
}

// rulesTableSeed makes the Edge hold one process (1) with the leaving style
// (1) running and the entering style (2), the claims given, a node row for
// every position either names, and each leaving position seated with a bin.
// Whatever the previous row seeded is deleted first: one Edge serves every
// row, as the preview writes nothing, and the rows' answers are the same as a
// fresh Edge's per row (checked when the table was made, 2026-11-26).
func rulesTableSeed(t *testing.T, eng *Engine, leave, enter []domain.NodeClaim, binTypes [][2]string) {
	t.Helper()
	db := eng.db
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.DB.Exec(q, args...); err != nil {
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
		rulesInsertClaim(t, db, c)
	}
	names := make([]string, 0, len(nodes))
	for n := range nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, n := range names {
		mustExec(`INSERT INTO process_nodes (id, process_id, core_node_name, code, name, sequence, enabled)
			VALUES (?, 1, ?, ?, ?, ?, 1)`, i+1, n, n, n, i+1)
		if _, err := db.EnsureProcessNodeRuntime(int64(i + 1)); err != nil {
			t.Fatalf("runtime %s: %v", n, err)
		}
	}
	// The leaving style's positions hold a bin; every other node's carrier
	// has departed.
	mustExec(`UPDATE process_node_runtime_states SET active_bin_id=NULL, lineside_source=?`, string(domain.CarrierDeparted))
	for _, c := range leave {
		for _, p := range c.Positions() {
			mustExec(`UPDATE process_node_runtime_states SET active_bin_id=900000+process_node_id, lineside_source=''
				WHERE process_node_id IN (SELECT id FROM process_nodes WHERE core_node_name=?)`, p)
		}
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
func rulesInsertClaim(t *testing.T, db *store.DB, c domain.NodeClaim) {
	t.Helper()
	if _, err := db.DB.Exec(`INSERT INTO style_node_claims (style_id, core_node_name, role, swap_mode, payload_code,
		inbound_source, outbound_destination, paired_core_node, inbound_staging, outbound_staging)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.StyleID, c.CoreNodeName, string(c.Role), string(c.SwapMode), c.PayloadCode, c.InboundSource,
		c.OutboundDestination, c.PairedCoreNode, c.InboundStaging, c.OutboundStaging); err != nil {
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

// rulesAlt is the alt column: at each traded position (a swap whose two claims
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
// trade at one position.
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

// rulesClaimAt is the claim of the style whose positions include node.
func rulesClaimAt(claims []domain.NodeClaim, node string) *domain.NodeClaim {
	for i := range claims {
		for _, p := range claims[i].Positions() {
			if p == node {
				return &claims[i]
			}
		}
	}
	return nil
}

// rulesAltTrip is the other reading of rule 7 at one traded position, with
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
