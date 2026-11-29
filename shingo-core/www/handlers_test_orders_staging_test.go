package www

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/shared/parkvectors"
	"shingo/shared/swapwords"
)

// handlers_test_orders_staging_test.go — the /test-orders page's swaps
// against the Edge's: the shapes they are built from (shared/parkvectors), the
// refusals of what the Edge does not build, and the Core-side mirror of the
// Edge's TestEveryStagingDropoffIsDeclared
// (shingo-edge/engine/material_orders_invariant_test.go).
//
// ── WHO AUTHORS STAGING DROPOFFS ──────────────────────────────────────────
//
// Three parties build complex-order plans: the Edge's step builders, the
// operator's staged form (apiManualOrderSubmit — fixed at handlers_orders.go,
// pinned by TestStagedOrder_DeclaresTheStagingDropoffExclusive), and THESE
// two /test-orders handlers — the Kafka route and the direct route. Their own
// step lists together carried SIX undeclared staging dropoffs (two_robot
// resupply + single_robot × both handlers). Since 2026-11-28 the page has no
// lists of its own: both routes send the Edge's legs, put onto the form by
// buildPageSwap, so a staging dropoff is declared here exactly when the Edge
// declares it, and this fence checks that the putting-on keeps it.
//
// The fix's first pass missed the operator door entirely because the
// investigation had been reading the Edge builders; this fence exists so
// the next author is found by enumeration rather than by an incident.
//
// ── WHY DECLARING IT MATTERS (the same sentence as the Edge's) ────────────
//
// Core gates its destination checks on node ROLE, and a staging node fails
// that test — it is seeded as a station with no parent, so Core reads "not
// a storage slot" and both the capacity check and the slot reservation
// stand down. Nothing reserves the node and nothing asks whether it is
// free, so a second order takes it while the first robot is on its way.
//
// AND THE LINE HALF IS ASSERTED TOO, in both directions: a dropoff at the
// CELL (location) or an Index Swap's back position must not be declared —
// gating a line/cell dropoff re-creates the deadlock Core's 2b05dce fixed —
// and a staging dropoff must be.
//
// MUTATION (verified 2026-11-28): make pageLeg clear ExclusiveSlot on every
// step. All six staging dropoffs report undeclared: the 2-Robot Swap's one and
// the 1-Robot Swap's two, for each role.
func TestEveryWwwStagingDropoffIsDeclared(t *testing.T) {
	t.Parallel()

	staging := map[string]bool{"IN-STAGING": true, "OUT-STAGING": true}
	cell := map[string]bool{"CELL-LINE": true, "CELL-BACK": true, "MARKET": true, "MARKET-EMPTIES": true}

	// Every order the page sends, for every mode, both roles.
	legs := map[string][]protocol.ComplexOrderStep{}
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, mode := range protocol.ConfigurableSwapModes() {
			for _, leg := range []string{"", "backfill"} {
				orders, err := buildPageSwap(complexSwapRequest{CycleMode: mode, Role: role, Leg: leg,
					Location: "CELL-LINE", PairedCoreNode: "CELL-BACK", InboundStaging: "IN-STAGING",
					OutboundStaging: "OUT-STAGING", InboundSource: "MARKET-EMPTIES",
					OutboundDestination: "MARKET", PayloadCode: "PART-A"})
				if err != nil {
					continue // a leg the mode has not; TestTestOrdersSwapsAreTheEdgesShapes walks them
				}
				for i, o := range orders {
					legs[fmt.Sprintf("%s %s %q order %d", role, mode, leg, i)] = o.Steps
				}
			}
		}
	}

	seen := 0
	for name, steps := range legs {
		for i, s := range steps {
			if s.Action != protocol.ActionDropoff {
				continue
			}
			if staging[s.Node] {
				seen++
				if !s.ExclusiveSlot {
					t.Errorf("%s step %d: dropoff at staging node %q is not declared exclusive.\n"+
						"Core cannot tell a staging node from a line node — one STATION node type, and the "+
						"staging designation lives in the Edge's cell config. Undeclared, both of Core's "+
						"destination gates stand down and a second order is free to take the node, so "+
						"the first robot arrives to find it full. The Edge's leg declares it: keep its ExclusiveSlot.",
						name, i, s.Node)
				}
			}
			if cell[s.Node] && s.ExclusiveSlot {
				t.Errorf("%s step %d: dropoff at cell/line/destination node %q is declared exclusive.\n"+
					"Gating a cell dropoff re-creates the deadlock Core's 2b05dce fixed — the location "+
					"field is the cell the swap happens at, and its sibling evac is on the way to clear it.",
					name, i, s.Node)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no staging dropoffs found in any order the page sends — the walk is empty, so this " +
			"test is vacuous and the fence guards nothing. Either the page stopped building or the " +
			"fixture stopped naming the staging nodes.")
	}
}

// TestTestOrdersSwapsAreTheEdgesShapes pins the page's swaps to the Edge's:
// for every configurable mode and both roles, each order the page sends is a
// steady leg of shared/parkvectors (written from the Edge's builders by
// shingo-edge/engine TestParkVectors_AreTheBuildersShapes) with the vectors'
// node names put onto the form's fields, the line's part onto the form's part,
// the process node onto the location, and a pair's legs naming each other.
//
// The map is stated here, not read from the page: the routing the page reads
// is home-fed (and produce-home-fed), whose source is HOME, staging STAGE and
// destination OUT (the Edge's parkRoutings, park_vectors_test.go), so a page
// that put HOME on the destination, dropped a leg, or built its own steps is
// red here.
func TestTestOrdersSwapsAreTheEdgesShapes(t *testing.T) {
	t.Parallel()
	form := map[string]string{"LINE": "F-LINE", "PAIR": "F-BACK", "HOME": "F-SRC", "STAGE": "F-ISTG",
		"OSTAGE": "F-OSTG", "OUT": "F-DST"}
	routing := map[protocol.ClaimRole]string{protocol.ClaimRoleConsume: "home-fed",
		protocol.ClaimRoleProduce: "produce-home-fed"}
	cases, err := parkvectors.Cases()
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, mode := range protocol.ConfigurableSwapModes() {
			// The units the page sends: a leg alone, or a pair together.
			units := map[string][]parkvectors.Case{}
			for _, c := range cases {
				if c.Config != routing[role] || c.Mode != string(mode) || c.Phase != "steady" {
					continue
				}
				key := c.Leg
				if c.Sibling != "" {
					key = "A" // a pair is sent from its A leg
				}
				units[key] = append(units[key], c)
			}
			if len(units) == 0 {
				t.Errorf("%s %s: no steady leg in the park vectors, so the page cannot send it", role, mode)
			}
			for leg, want := range units {
				name := fmt.Sprintf("%s %s leg %s", role, mode, leg)
				req := complexSwapRequest{CycleMode: mode, Role: role, Leg: leg, Location: "F-LINE",
					PairedCoreNode: "F-BACK", InboundSource: "F-SRC", InboundStaging: "F-ISTG",
					OutboundStaging: "F-OSTG", OutboundDestination: "F-DST", PayloadCode: "F-PART"}
				got, err := buildPageSwap(req)
				if err != nil {
					t.Errorf("%s: %v", name, err)
					continue
				}
				if len(got) != len(want) {
					t.Errorf("%s: the page sends %d orders, the Edge %d", name, len(got), len(want))
					continue
				}
				uuidOf := map[string]string{}
				for i, c := range want {
					uuidOf[c.Name] = got[i].OrderUUID
				}
				for i, c := range want {
					var steps []protocol.ComplexOrderStep
					if err := json.Unmarshal(c.Steps, &steps); err != nil {
						t.Fatal(err)
					}
					for j := range steps {
						steps[j].Node = form[steps[j].Node]
					}
					g := got[i]
					if !reflect.DeepEqual(g.Steps, steps) {
						t.Errorf("%s, order %d (%s):\n  page: %+v\n  Edge: %+v", name, i, c.Name, g.Steps, steps)
					}
					if g.ProcessNode != form[c.ProcessNode] || g.PayloadCode != "F-PART" {
						t.Errorf("%s, order %d: process node %q part %q, want %q %q", name, i,
							g.ProcessNode, g.PayloadCode, form[c.ProcessNode], "F-PART")
					}
					if g.SiblingUUID != uuidOf[c.Sibling] {
						t.Errorf("%s, order %d: names sibling %q, want %q (its pair's other leg)", name, i,
							g.SiblingUUID, uuidOf[c.Sibling])
					}
					seen++
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("no order compared: the walk is empty and pins nothing")
	}
}

// TestTestOrdersSwapRefusesWhatTheEdgeDoesNotBuild pins the page's refusals:
// a mode, leg or role the vectors hold no steady leg for is refused by name and
// nothing is built, and every field a swap's steps name is required except the
// source, which the form offers as "Core Decides" (its pickup names no node).
func TestTestOrdersSwapRefusesWhatTheEdgeDoesNotBuild(t *testing.T) {
	t.Parallel()
	full := complexSwapRequest{Location: "F-LINE", PairedCoreNode: "F-BACK", InboundSource: "F-SRC",
		InboundStaging: "F-ISTG", OutboundStaging: "F-OSTG", OutboundDestination: "F-DST", PayloadCode: "F-PART"}
	with := func(f func(*complexSwapRequest)) complexSwapRequest { r := full; f(&r); return r }
	for _, c := range []struct {
		name string
		req  complexSwapRequest
		want string
	}{
		{"simple is no swap", with(func(r *complexSwapRequest) { r.CycleMode = protocol.SwapModeSimple }),
			`invalid cycle_mode "simple": the page sends only a swap the Edge builds`},
		{"a loader is no swap", with(func(r *complexSwapRequest) { r.CycleMode = protocol.SwapModeManualSwap }),
			`invalid cycle_mode "manual_swap": the page sends only a swap the Edge builds`},
		{"a leg the mode has not", with(func(r *complexSwapRequest) { r.CycleMode, r.Leg = protocol.SwapModeSequential, "B" }),
			`invalid leg "B" for sequential`},
		{"a changeover leg", with(func(r *complexSwapRequest) { r.CycleMode, r.Leg = protocol.SwapModeTwoRobot, "supply" }),
			`invalid leg "supply" for two_robot`},
		{"a role", with(func(r *complexSwapRequest) { r.CycleMode, r.Role = protocol.SwapModeTwoRobot, "both" }),
			`invalid role "both": consume or produce`},
		{"2-Robot, no staging", with(func(r *complexSwapRequest) { r.CycleMode, r.InboundStaging = protocol.SwapModeTwoRobot, "" }),
			"inbound_staging is required for two_robot"},
		{"1-Robot, no outbound staging", with(func(r *complexSwapRequest) { r.CycleMode, r.OutboundStaging = protocol.SwapModeSingleRobot, "" }),
			"outbound_staging is required for single_robot"},
		{"Index, no back position", with(func(r *complexSwapRequest) { r.CycleMode, r.PairedCoreNode = protocol.SwapModeTwoRobotPressIndex, "" }),
			"paired_core_node is required for two_robot_press_index"},
		{"no outbound destination", with(func(r *complexSwapRequest) { r.CycleMode, r.OutboundDestination = protocol.SwapModeSequential, "" }),
			"outbound_destination is required for sequential"},
		{"a staging that is the source (the Edge's home-staging swap, no fetch)",
			with(func(r *complexSwapRequest) { r.CycleMode, r.InboundStaging = protocol.SwapModeTwoRobot, "F-SRC" }),
			"inbound_source and inbound_staging are one node, F-SRC: the page sends no swap for that"},
		{"two stagings, one node", with(func(r *complexSwapRequest) { r.CycleMode, r.OutboundStaging = protocol.SwapModeSingleRobot, "F-ISTG" }),
			"inbound_staging and outbound_staging are one node, F-ISTG: the page sends no swap for that"},
		{"a back position on the line", with(func(r *complexSwapRequest) {
			r.CycleMode, r.PairedCoreNode = protocol.SwapModeTwoRobotPressIndex, "F-LINE"
		}),
			"location and paired_core_node are one node, F-LINE: the page sends no swap for that"},
	} {
		legs, err := buildPageSwap(c.req)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: built %d orders, error %v; want the refusal %q", c.name, len(legs), err, c.want)
		}
	}

	// A source that is also the destination is the Edge's staged routing (a
	// loader's home feeds the line and takes the old bin back): sent, both legs.
	if legs, err := buildPageSwap(with(func(r *complexSwapRequest) {
		r.CycleMode, r.OutboundDestination = protocol.SwapModeTwoRobot, "F-SRC"
	})); err != nil || len(legs) != 2 {
		t.Errorf("2-Robot with the source as its destination: %d orders, %v; want the pair", len(legs), err)
	}

	// Core Decides: a blank source leaves the source pickup's node blank, and
	// only that step's.
	legs, err := buildPageSwap(with(func(r *complexSwapRequest) {
		r.CycleMode, r.Leg, r.InboundSource = protocol.SwapModeSequential, "backfill", ""
	}))
	if err != nil || len(legs) != 1 {
		t.Fatalf("Order B with Core Decides: %d orders, %v", len(legs), err)
	}
	for i, s := range legs[0].Steps {
		if (s.Node == "") != (i == 0) || legs[0].Steps[0].Action != protocol.ActionPickup {
			t.Errorf("Order B with Core Decides: step %d %+v; want only the opening pickup to name no node", i, s)
		}
	}
}

// TestTestOrdersPage_NamesEachSwapTypeFromTheOneTable pins that the page's two
// swap-type pickers (the Kafka form's and the direct form's) name each type by
// the one table's word (shared/swapwords, which the Edge's screens read too;
// the owner's eighth answers), offer every type a recipe can take
// (protocol.ConfigurableSwapModes), and that the page's template and script
// spell no swap word of their own: a hand-written word is the copy that
// drifts.
func TestTestOrdersPage_NamesEachSwapTypeFromTheOneTable(t *testing.T) {
	t.Parallel()
	page := renderPage(t, "test-orders.html", map[string]any{"Page": "test-orders", "NodesJSON": "[]", "PayloadsJSON": "[]"})
	option := regexp.MustCompile(`<option value="([^"]*)">([^<]*)</option>`)
	for _, id := range []string{"kc-cycle-mode", "cx-cycle-mode"} {
		start := strings.Index(page, `id="`+id+`"`)
		if start < 0 {
			t.Fatalf("the page draws no #%s", id)
		}
		end := strings.Index(page[start:], "</select>")
		var offered []string
		for _, m := range option.FindAllStringSubmatch(page[start:start+end], -1) {
			offered = append(offered, m[1])
			if want := swapwords.Word(protocol.SwapMode(m[1])); m[2] != want {
				t.Errorf("#%s names %s %q, the one table %q", id, m[1], m[2], want)
			}
		}
		for _, mode := range protocol.ConfigurableSwapModes() {
			if !slices.Contains(offered, string(mode)) {
				t.Errorf("#%s offers no %s (offers %v)", id, mode, offered)
			}
		}
	}
	for _, src := range []string{"templates/test-orders.html", "static/pages/test-orders.js"} {
		body, err := fs.ReadFile(templateFS, src)
		if err != nil {
			body, err = os.ReadFile(src)
		}
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		for i, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			for _, mode := range protocol.ConfigurableSwapModes() {
				if w := swapwords.Word(mode); strings.Contains(line, w) {
					t.Errorf("%s:%d spells %q itself; name it through the one table (swapWord)", src, i+1, w)
				}
			}
		}
	}
}
