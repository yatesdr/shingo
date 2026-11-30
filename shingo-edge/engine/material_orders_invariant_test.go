package engine

import (
	"testing"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// TestSwapBuilders_EveryLegEndsOnADropoff: every leg the swap builders make
// ends on a dropoff, an invariant Core depends on without stating it. Core
// derives order.DeliveryNode from the last pickup or dropoff of a leg
// (extractEndpoints), and patchRedirectSegments rewrites the final segment's
// last dropoff to it so a redirect issued while the order was staged reaches
// the robot. A leg ending on a pickup would re-aim the robot's final drop at a
// pickup node, silently. A new mode that needs such a leg is not a local
// decision.
func TestSwapBuilders_EveryLegEndsOnADropoff(t *testing.T) {
	t.Parallel()

	claim := func() *processes.NodeClaim {
		return &processes.NodeClaim{
			CoreNodeName:        "PRESS",
			Role:                protocol.ClaimRoleConsume,
			InboundSource:       "MARKET-EMPTIES",
			InboundStaging:      "IN-STAGING",
			OutboundStaging:     "OUT-STAGING",
			OutboundDestination: "MARKET",
			PairedCoreNode:      "INDEX-B",
		}
	}

	twoRobotA, twoRobotB := BuildTwoRobotSwapSteps(claim())
	pi2R1, pi2R2 := BuildTwoRobotPressIndexSwapSteps(claim())
	// Flipped (RefillBy (Robot 2)): R1 evac-only, R2 indexes AND refills.
	// Every leg invariant applies to the new shapes unchanged — that is the
	// point of running them through the same table rather than asserting the
	// step lists somewhere else.
	flipped := func() *processes.NodeClaim {
		c := claim()
		c.RefillBy = protocol.RefillByIndexRobot
		return c
	}
	fl2R1, fl2R2 := BuildTwoRobotPressIndexSwapSteps(flipped())

	legs := []struct {
		name  string
		steps []protocol.ComplexOrderStep
	}{
		{"single_robot", BuildSingleSwapSteps(claim())},
		{"sequential removal", BuildSequentialRemovalSteps(claim())},
		{"sequential backfill", BuildSequentialBackfillSteps(claim())},
		{"two_robot A", twoRobotA},
		{"two_robot B", twoRobotB},
		{"press_index 2-pos R1", pi2R1},
		{"press_index 2-pos R2", pi2R2},
		{"press_index FLIPPED 2-pos R1", fl2R1},
		{"press_index FLIPPED 2-pos R2", fl2R2},
	}
	from, to := claim(), claim()
	to.CoreNodeName = "PRESS-B"
	for name, steps := range keepStagedLegs(claim(), from, to) {
		legs = append(legs, struct {
			name  string
			steps []protocol.ComplexOrderStep
		}{name, steps})
	}

	for _, leg := range legs {
		t.Run(leg.name, func(t *testing.T) {
			if len(leg.steps) == 0 {
				t.Fatal("builder produced no steps — the claim fixture is missing a required field")
			}
			last := leg.steps[len(leg.steps)-1]
			if last.Action != protocol.ActionDropoff {
				t.Errorf("leg ends on %q at %q, want a dropoff.\n"+
					"Core's extractEndpoints takes the last pickup-OR-dropoff as the order's delivery_node, and "+
					"patchRedirectSegments rewrites the leg's final dropoff to that value — so a leg ending on a pickup "+
					"makes Core re-aim the robot's last drop at the node it picked up from. This is not a local change.",
					last.Action, last.Node)
			}
		})
	}
}

// TestEveryEdgeAuthoredWaitIsStamped: every wait this station authors, in
// every builder, declares that the station owns it (WaitKind station, exactly).
// The stamp is made, not inferred: the Edge holds the plan it authored, and an
// unstamped wait cannot tell "unmarked because I own it" from "unmarked because
// nobody said", for the Edge or the board it draws. It also keeps Core's kinds
// out: a lane or vacate wait is Core's to author and release
// (protocol.IsCoreWaitKind), and a station builder that wrote one would hand
// Core a wait whose fact Core never stamped.
//
// Scar: the sim operator guessed at unmarked waits with a three-strike retry
// cap, and guessed wrong.
func TestEveryEdgeAuthoredWaitIsStamped(t *testing.T) {
	t.Parallel()

	claim := func() *processes.NodeClaim {
		return &processes.NodeClaim{
			CoreNodeName:        "PRESS",
			Role:                protocol.ClaimRoleConsume,
			InboundSource:       "MARKET-EMPTIES",
			InboundStaging:      "IN-STAGING",
			OutboundStaging:     "OUT-STAGING",
			OutboundDestination: "MARKET",
			PairedCoreNode:      "INDEX-B",
		}
	}
	// Flipped press-index shapes go through the same wait-stamp check: the
	// flip moves steps between legs, and an unstamped wait is exactly the kind
	// of thing that rides along in a move.
	flipped2 := func() *processes.NodeClaim {
		c := claim()
		c.RefillBy = protocol.RefillByIndexRobot
		return c
	}
	fl2R1b, fl2R2b := BuildTwoRobotPressIndexSwapSteps(flipped2())
	from, to := claim(), claim()
	to.CoreNodeName = "PRESS-B"

	twoRobotA, twoRobotB := BuildTwoRobotSwapSteps(claim())
	pi2R1, pi2R2 := BuildTwoRobotPressIndexSwapSteps(claim())
	swapCO := BuildSwapChangeoverSteps(from, to, "PRESS-B", "PRESS")
	toolCO := toolChangeLeg(from, to)

	legs := map[string][]protocol.ComplexOrderStep{
		"release":                      BuildReleaseSteps(claim()),
		"staged release":               BuildStagedReleaseSteps(claim()),
		"single_robot":                 BuildSingleSwapSteps(claim()),
		"sequential removal":           BuildSequentialRemovalSteps(claim()),
		"sequential backfill":          BuildSequentialBackfillSteps(claim()),
		"two_robot A":                  twoRobotA,
		"two_robot B":                  twoRobotB,
		"press_index FLIPPED 2-pos R1": fl2R1b,
		"press_index FLIPPED 2-pos R2": fl2R2b,
		"press_index 2-pos R1":         pi2R1,
		"press_index 2-pos R2":         pi2R2,
		"changeover swap A":            swapCO.SupplySteps(),
		"changeover swap B":            swapCO.EvacSteps(),
		"changeover tool change":       toolCO,
	}
	for name, steps := range keepStagedLegs(claim(), from, to) {
		legs[name] = steps
	}

	seen := 0
	for name, steps := range legs {
		for i, s := range steps {
			if s.Action != protocol.ActionWait {
				continue
			}
			seen++
			if s.WaitKind != waitKindStation {
				t.Errorf("%s step %d: wait at %q carries wait_kind %q, want %q.\n"+
					"Every wait this file authors is a STATION fact — the line has cleared, the tooling "+
					"is done, the operator is ready — and Core cannot observe any of them. An unstamped "+
					"wait reaches the far side as an unowned step: the board cannot say whether to offer "+
					"Release, which is how three robots sat for a whole soak. Build it with "+
					"stationWait().", name, i, s.Node, s.WaitKind, waitKindStation)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no wait steps found in any builder — the fixture stopped exercising them, so this " +
			"test is now vacuous")
	}
}

// TestEveryStagingDropoffIsDeclared: every dropoff this station authors at a
// staging node declares that the node holds one bin (ExclusiveSlot on
// protocol.ComplexOrderStep), and no line dropoff does. Core gates its
// destination checks on node role, a staging node reads as a station with no
// parent, and the staging designation lives in this side's cell config, so the
// station is the one party that knows. Undeclared, two orders take one staging
// node; declared on a line node, a supply leg waits on the node its sibling
// evac is clearing, a deadlock.
//
// MUTATION: a plain literal from stagingDropoff fails eight legs.
func TestEveryStagingDropoffIsDeclared(t *testing.T) {
	t.Parallel()

	claim := func() *processes.NodeClaim {
		return &processes.NodeClaim{
			CoreNodeName:        "PRESS",
			Role:                protocol.ClaimRoleConsume,
			InboundSource:       "MARKET-EMPTIES",
			InboundStaging:      "IN-STAGING",
			OutboundStaging:     "OUT-STAGING",
			OutboundDestination: "MARKET",
			PairedCoreNode:      "INDEX-B",
		}
	}
	from, to := claim(), claim()
	to.CoreNodeName = "PRESS-B"

	// The staging nodes, by name — the same two every fixture claim carries. A
	// dropoff at one of these is staging; a dropoff anywhere else is not.
	staging := map[string]bool{"IN-STAGING": true, "OUT-STAGING": true}
	// The nodes that must never be declared: a line dropoff gated this way is
	// the supply-behind-evac deadlock coming back.
	line := map[string]bool{"PRESS": true, "PRESS-B": true, "INDEX-B": true}

	twoRobotA, twoRobotB := BuildTwoRobotSwapSteps(claim())
	pi2R1, pi2R2 := BuildTwoRobotPressIndexSwapSteps(claim())
	swapCO := BuildSwapChangeoverSteps(from, to, "PRESS-B", "PRESS")
	toolCO := toolChangeLeg(from, to)

	legs := map[string][]protocol.ComplexOrderStep{
		"release":                BuildReleaseSteps(claim()),
		"staged release":         BuildStagedReleaseSteps(claim()),
		"single_robot":           BuildSingleSwapSteps(claim()),
		"sequential removal":     BuildSequentialRemovalSteps(claim()),
		"sequential backfill":    BuildSequentialBackfillSteps(claim()),
		"two_robot A":            twoRobotA,
		"two_robot B":            twoRobotB,
		"press_index 2-pos R1":   pi2R1,
		"press_index 2-pos R2":   pi2R2,
		"changeover swap A":      swapCO.SupplySteps(),
		"changeover swap B":      swapCO.EvacSteps(),
		"changeover tool change": toolCO,
	}
	for name, steps := range keepStagedLegs(claim(), from, to) {
		legs[name] = steps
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
						"Core cannot tell a staging node from a line node — one STATION node type, an "+
						"advisory Kind that is never persisted, and the staging designation living in "+
						"OUR cell config. Undeclared, both of Core's destination gates stand down and "+
						"a second order is free to take the node, so the first robot arrives to find "+
						"it full. Build it with stagingDropoff().", name, i, s.Node)
				}
			}
			if line[s.Node] && s.ExclusiveSlot {
				t.Errorf("%s step %d: dropoff at LINE node %q is declared exclusive.\n"+
					"A supply leg delivers to a line node that a sibling evac is on its way to clear. "+
					"Gating it re-creates the deadlock Core's 2b05dce fixed — which is the whole "+
					"reason Core's role test excludes line nodes rather than checking everything.",
					name, i, s.Node)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no staging dropoffs found in any builder — the fixture stopped exercising them, so " +
			"this test is now vacuous")
	}
}

// TestPressIndexSteadyState_IndexLegPicksUpEmpty: the steady-state press-index
// index leg (R2) fetches the on-deck carrier as an empty: every R2 pickup at a
// paired or on-deck node carries Empty=true, so Core drops the payload filter
// and a wrong-part stamp on that empty does not block the pickup.
//
// Scar: a half-cutover wrong-part stamp on the on-deck empty hung Hopkinsville.
func TestPressIndexSteadyState_IndexLegPicksUpEmpty(t *testing.T) {
	t.Parallel()

	claim := func() *processes.NodeClaim {
		return &processes.NodeClaim{
			CoreNodeName:        "PRESS",
			Role:                protocol.ClaimRoleProduce,
			InboundSource:       "MARKET-EMPTIES",
			OutboundDestination: "MARKET",
			PairedCoreNode:      "INDEX-B",
		}
	}

	// 2-position: R2 = wait(B) → pickup(B, empty) → dropoff(PRESS).
	_, r2 := BuildTwoRobotPressIndexSwapSteps(claim())
	assertIndexPickupsEmpty(t, "2-pos", r2, map[string]bool{"INDEX-B": true})

	// A CONSUME press-index would index FULL bins, not empties — its index
	// pickups must stay full (produce-scoped flagging).
	consume := &processes.NodeClaim{
		CoreNodeName:        "PRESS",
		Role:                protocol.ClaimRoleConsume,
		InboundSource:       "MARKET-EMPTIES",
		OutboundDestination: "MARKET",
		PairedCoreNode:      "INDEX-B",
	}
	_, cr2 := BuildTwoRobotPressIndexSwapSteps(consume)
	for _, s := range cr2 {
		if s.Action == protocol.ActionPickup && s.Empty {
			t.Errorf("consume press-index index pickup must NOT be Empty (it indexes a full bin): %+v", s)
		}
	}
}

// assertIndexPickupsEmpty checks every pickup at an on-deck node carries Empty.
func assertIndexPickupsEmpty(t *testing.T, label string, steps []protocol.ComplexOrderStep, onDeck map[string]bool) {
	t.Helper()
	seen := map[string]bool{}
	for _, s := range steps {
		if s.Action != protocol.ActionPickup || !onDeck[s.Node] {
			continue
		}
		seen[s.Node] = true
		if !s.Empty {
			t.Errorf("%s: index-leg pickup at on-deck node %q must be Empty (it fetches an empty carrier; a wrong-part stamp must not block it)", label, s.Node)
		}
	}
	for node := range onDeck {
		if !seen[node] {
			t.Errorf("%s: expected an index-leg pickup at on-deck node %q", label, node)
		}
	}
}

// TestSingleRobotChangeover_TheFetchNamesTheIncomingPart: the single_robot
// changeover order carries the FROM payload (it lifts the outgoing bin), so the
// step that fetches the new carrier names the TO part, or Core judges it
// against the outgoing one. The collect at inbound staging is the relay of the
// carrier this order parked and names nothing: Core reads a pickup at a node its
// own plan set down on as that carrier, not as a source, so no stray bin on
// staging can answer it. When the part does not change, the fetch says nothing.
func TestSingleRobotChangeover_TheFetchNamesTheIncomingPart(t *testing.T) {
	t.Parallel()
	{
		for _, c := range []struct{ to, want string }{{"P-TO", "P-TO"}, {"P-FROM", ""}} {
			from := goldenClaim(protocol.ClaimRoleConsume, protocol.SwapModeSingleRobot, "P-FROM", false)
			to := goldenClaim(protocol.ClaimRoleConsume, protocol.SwapModeSingleRobot, c.to, false)
			d := BuildSwapChangeoverSteps(from, to, "", "")
			var fetches, collects []protocol.ComplexOrderStep
			for _, s := range d.EvacSteps() {
				switch {
				case s.Action == protocol.ActionPickup && s.Node == to.InboundSource:
					fetches = append(fetches, s)
				case s.Action == protocol.ActionPickup && s.Node == to.InboundStaging:
					collects = append(collects, s)
				}
			}
			if len(fetches) != 1 || fetches[0].PayloadCode != c.want || fetches[0].Empty {
				t.Errorf("to=%s: fetches %+v, want one naming %q, not Empty", c.to, fetches, c.want)
			}
			if len(collects) != 1 || collects[0] != relayPickup(to.InboundStaging) {
				t.Errorf("to=%s: collects %+v, want the one relay %+v", c.to, collects, relayPickup(to.InboundStaging))
			}
		}
	}
}

// keepStagedLegs is every step list a keep-staged claim sends, for the builder
// walks: the steady two-robot pair and single-robot swap, and both changeover
// shapes for a keep-staged to-claim, all fetching from the spot. base is a claim fixture;
// from and to are the walk's changeover pair, to being the keep-staged one.
func keepStagedLegs(base, from, to *processes.NodeClaim) map[string][]protocol.ComplexOrderStep {
	ks := *base
	ks.KeepStagedNode = ks.InboundStaging
	ksTo := *to
	ksTo.KeepStagedNode = ksTo.InboundStaging
	a, b := BuildTwoRobotSwapSteps(&ks)
	// Both changeover shapes, whatever from's own type: the swap's builders.
	twoSupply, twoEvac := swap{from: from, to: &ksTo, at: ksTo.InboundStaging, wait: readyWait}.twoRobot()
	single := swap{from: from, to: &ksTo, at: ksTo.InboundStaging, park: from.OutboundStaging, wait: readyWait}.singleRobot()
	return map[string][]protocol.ComplexOrderStep{
		"keep-staged two_robot A":                 a,
		"keep-staged two_robot B":                 b,
		"keep-staged single_robot":                BuildSingleSwapSteps(&ks),
		"keep-staged changeover two_robot supply": twoSupply,
		"keep-staged changeover two_robot evac":   twoEvac,
		"keep-staged changeover single_robot B":   single,
	}
}

// toolChangeLeg is the tool change's one leg at from's node (toolingPositionAction),
// held at inbound staging, for the builder walks.
func toolChangeLeg(from, to *processes.NodeClaim) []protocol.ComplexOrderStep {
	a := toolingPositionAction(toolingPress{from: from, to: to, positions: []string{from.CoreNodeName},
		staging: "IN-STAGING"},
		from.CoreNodeName, &processes.Node{ID: 1, Name: from.CoreNodeName, CoreNodeName: from.CoreNodeName})
	return a.SupplyOrder.Complex.Steps
}
