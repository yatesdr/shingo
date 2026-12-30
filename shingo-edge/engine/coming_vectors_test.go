package engine

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/comingvectors"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/release"
	"shingoedge/store"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

var updateComingVectors = flag.Bool("update-coming-vectors", false,
	"rewrite shared/comingvectors/vectors.json from the step builders")

// comingVectorsPath is the shared file, from this package's directory.
var comingVectorsPath = filepath.Join("..", "..", "shared", "comingvectors", "vectors.json")

// moreLegsPath is the shared file of the legs vectors.json does not hold
// (buildMoreLegs). Core's cancel census reads it by its path, as this does.
var moreLegsPath = filepath.Join("..", "..", "shared", "comingvectors", "legs.json")

// moreLegs is legs.json, decoded.
func moreLegs(t *testing.T) []comingvectors.Case {
	t.Helper()
	raw, err := os.ReadFile(moreLegsPath)
	testutil.MustNoErr(t, err, "read legs.json")
	var out []comingvectors.Case
	testutil.MustNoErr(t, json.Unmarshal(raw, &out), "decode legs.json")
	return out
}

// buildComingVectors is every leg shape the builders write, steady state and
// changeover, for every swap mode, both roles, flipped and unflipped, plus the
// plain orders; each with
// protocol.OrderPlacesBinAt's answer at every node it names. Then the two
// stored shapes the type decides (a plain order carrying a plan, a complex row
// with no steps stored).
func buildComingVectors(t *testing.T) []comingvectors.Case {
	t.Helper()
	var out []comingvectors.Case
	add := func(name string, orderType protocol.OrderType, steps []protocol.ComplexOrderStep, delivery string) {
		if c, ok := comingVector(t, name, orderType, steps, delivery); ok {
			out = append(out, c)
		}
	}
	addSwapLegs(t, swapVariant{}, add)
	add("plain/retrieve to the on-deck", protocol.OrderTypeRetrieve, nil, "B")
	add("plain/retrieve_empty to the on-deck", protocol.OrderTypeRetrieveEmpty, nil, "B")
	add("plain/move off the on-deck to the outbound", protocol.OrderTypeMove, nil, "OUT")
	add("plain/store to the outbound", protocol.OrderTypeStore, nil, "OUT")
	// The type decides, not whether steps are present: a plain order carrying
	// Core's persisted transport plan places at its delivery node alone, and a
	// complex row whose steps were never stored (a reconcile projection) reads
	// as placing at every node asked (the caller's rule,
	// protocol/places_bin_at.go), not as a plain order at its delivery.
	add("plain/retrieve to the on-deck, carrying Core's plan", protocol.OrderTypeRetrieve,
		[]protocol.ComplexOrderStep{{Action: protocol.ActionPickup, Node: "IN"}, {Action: protocol.ActionDropoff, Node: "B"}}, "B")
	out = append(out, comingvectors.Case{Name: "complex/steps never stored (a row Core projected)",
		OrderType: string(protocol.OrderTypeComplex), DeliveryNode: "LINE", Places: map[string]bool{"LINE": true, "B": true}})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// buildMoreLegs is the leg shapes vectors.json does not hold: each swap leg a
// variant of the fixture changes (moreSwapVariants; the leg without it is in
// vectors.json), a Sequential line's backfill B alone, and the legs built
// outside the swap door (otherBuilderLegs). Same fixture and same Places as
// buildComingVectors.
func buildMoreLegs(t *testing.T) []comingvectors.Case {
	t.Helper()
	twins := map[string]string{}
	for _, c := range buildComingVectors(t) {
		twins[c.Name] = string(c.Steps)
	}
	var out []comingvectors.Case
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		claim := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: protocol.SwapModeSequential, Role: role,
			InboundSource: "IN", InboundStaging: "IN-STG", OutboundStaging: "OUT-STG", OutboundDestination: "OUT",
			PayloadCode: "PART", PairedCoreNode: "B"}
		if c, ok := comingVector(t, "sequential/"+string(role)+"/backfill B, standalone", protocol.OrderTypeComplex,
			BuildSequentialBackfillSteps(claim), ""); ok {
			out = append(out, c)
			twins[c.Name] = string(c.Steps)
		}
	}
	for _, v := range moreSwapVariants() {
		addSwapLegs(t, v, func(name string, orderType protocol.OrderType, steps []protocol.ComplexOrderStep, delivery string) {
			c, ok := comingVector(t, name, orderType, steps, delivery)
			if !ok {
				return
			}
			if twin, seen := twins[strings.Replace(name, "/"+v.name, "", 1)]; seen && twin == string(c.Steps) {
				return // the variant changes nothing on this leg
			}
			out = append(out, c)
		})
	}
	for _, leg := range otherBuilderLegs() {
		if c, ok := comingVector(t, leg.name, protocol.OrderTypeComplex, leg.steps, ""); ok {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// swapVariant is the fixture's claim changed one way, over the swap modes it
// is asked of; name joins the case's name after the mode and role.
type swapVariant struct {
	name  string
	modes []protocol.SwapMode
	edit  func(*processes.NodeClaim)
	// changeoverOnly: the mode has no swap of its own (BuildSwapDispatch
	// refuses it), only the changeover's.
	changeoverOnly bool
}

// steadySwapModes are the line swap modes vectors.json holds.
var steadySwapModes = []protocol.SwapMode{protocol.SwapModeSingleRobot, protocol.SwapModeTwoRobot,
	protocol.SwapModeTwoRobotPressIndex, protocol.SwapModeSequential}

// moreSwapVariants: a kept spot on the claim, its inbound staging, the one node
// a save allows it (claimrules.KeptSpotRefused); no staging on either side (the
// direct trip, rule 8); a Sequential line with no partner (a one-node line);
// and a press position (domain.SwapModePressPosition) as the planner
// synthesizes one.
func moreSwapVariants() []swapVariant {
	return []swapVariant{
		{name: "kept spot", modes: steadySwapModes,
			edit: func(c *processes.NodeClaim) { c.InboundStaging, c.KeepStagedNode = "SPOT", "SPOT" }},
		{name: "no staging", modes: []protocol.SwapMode{protocol.SwapModeSingleRobot, protocol.SwapModeTwoRobot},
			edit: func(c *processes.NodeClaim) { c.InboundStaging, c.OutboundStaging = "", "" }},
		{name: "one node", modes: []protocol.SwapMode{protocol.SwapModeSequential},
			edit: func(c *processes.NodeClaim) { c.PairedCoreNode = "" }},
		{name: "position", modes: []protocol.SwapMode{pressPositionSwapMode}, changeoverOnly: true,
			edit: func(c *processes.NodeClaim) { c.PairedCoreNode = "" }},
	}
}

// comingVector is one case: the leg as stored, with
// protocol.OrderPlacesBinAt's answer at every node it names. A complex leg
// with no steps is no case (false).
func comingVector(t *testing.T, name string, orderType protocol.OrderType, steps []protocol.ComplexOrderStep,
	delivery string) (comingvectors.Case, bool) {
	t.Helper()
	if orderType == protocol.OrderTypeComplex && len(steps) == 0 {
		return comingvectors.Case{}, false
	}
	places := map[string]bool{}
	for _, s := range steps {
		if s.Node != "" {
			places[s.Node] = protocol.OrderPlacesBinAt(orderType, steps, delivery, s.Node)
		}
	}
	if delivery != "" {
		places[delivery] = protocol.OrderPlacesBinAt(orderType, steps, delivery, delivery)
	}
	var raw json.RawMessage
	if len(steps) > 0 {
		var err error
		if raw, err = json.Marshal(steps); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	return comingvectors.Case{Name: name, OrderType: string(orderType), Steps: raw,
		DeliveryNode: delivery, Places: places}, true
}

// addSwapLegs adds every swap leg the swap door writes (BuildSwapDispatch,
// BuildSwapChangeoverSteps), for each swap mode, both roles, flipped and
// unflipped: LINE fed from IN through IN-STG, out through OUT-STG to OUT, the
// entering style's part NEXT. A variant edits both claims and names the case;
// on a Sequential line it adds the backfill B alone
// (BuildSequentialBackfillSteps), which the swap door does not write. The zero
// variant is vectors.json's.
func addSwapLegs(t *testing.T, v swapVariant,
	add func(name string, orderType protocol.OrderType, steps []protocol.ComplexOrderStep, delivery string)) {
	t.Helper()
	node := &processes.Node{ID: 1, Name: "LINE", CoreNodeName: "LINE"}
	modes := v.modes
	if v.name == "" {
		modes = steadySwapModes
	}
	for _, mode := range modes {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
			for _, flipped := range []bool{false, true} {
				press := mode == protocol.SwapModeTwoRobotPressIndex
				if !press && flipped {
					continue
				}
				claim := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: mode, Role: role,
					RefillBy: refillFor(flipped), InboundSource: "IN", InboundStaging: "IN-STG",
					OutboundStaging: "OUT-STG", OutboundDestination: "OUT", PayloadCode: "PART"}
				if mode != protocol.SwapModeSingleRobot {
					claim.PairedCoreNode = "B"
				}
				name := string(mode) + "/" + string(role)
				if flipped {
					name += "/flipped"
				}
				if v.name != "" {
					v.edit(claim)
					name += "/" + v.name
				}
				to := *claim
				to.PayloadCode = "NEXT"
				if !v.changeoverOnly {
					d, err := BuildSwapDispatch(node, claim)
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					if d != nil {
						add(name+"/steady/A", protocol.OrderTypeComplex, d.steps(0), "")
						add(name+"/steady/B", protocol.OrderTypeComplex, d.steps(1), "")
					}
				}
				c := BuildSwapChangeoverSteps(claim, &to, "B", "LINE")
				if c.supply != nil && c.evac != nil {
					add(name+"/changeover/evac", protocol.OrderTypeComplex, c.EvacSteps(), "")
					add(name+"/changeover/supply", protocol.OrderTypeComplex, c.SupplySteps(), "")
				} else {
					add(name+"/changeover/A", protocol.OrderTypeComplex, c.SupplySteps(), "")
					add(name+"/changeover/B", protocol.OrderTypeComplex, c.EvacSteps(), "")
				}
				if v.name != "" && mode == protocol.SwapModeSequential {
					add(name+"/backfill B, standalone", protocol.OrderTypeComplex, BuildSequentialBackfillSteps(claim), "")
				}
			}
		}
	}
}

// builtLeg is one leg a builder outside the swap door writes, by its case name.
type builtLeg struct {
	name  string
	steps []protocol.ComplexOrderStep
}

// otherBuilderLegs is every leg shape the step builders write outside the swap
// door (swapAt, BuildSwapDispatch): a line's release, the tool change's trip
// and holds, the carry-over round trip, a quality hold off a curtained
// position. The claims are buildComingVectors' fixture: LINE fed from IN
// through IN-STG, out through OUT-STG to OUT, the entering style's part NEXT.
func otherBuilderLegs() []builtLeg {
	var out []builtLeg
	leg := func(name string, steps []protocol.ComplexOrderStep) {
		out = append(out, builtLeg{name: name, steps: steps})
	}
	claimFor := func(role protocol.ClaimRole, mode protocol.SwapMode) (*processes.NodeClaim, *processes.NodeClaim) {
		from := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: mode, Role: role,
			InboundSource: "IN", InboundStaging: "IN-STG", OutboundStaging: "OUT-STG", OutboundDestination: "OUT",
			PayloadCode: "PART", ContainmentDestination: "CONT"}
		to := *from
		to.PayloadCode = "NEXT"
		return from, &to
	}
	consume, _ := claimFor(protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot)
	leg("release/off the line", BuildReleaseSteps(consume))
	leg("release/staged off the line", BuildStagedReleaseSteps(consume))
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		from, to := claimFor(role, protocol.SwapModeTwoRobot)
		name := "tool_change/" + string(role)
		leg(name+"/trip, held at staging", buildToolingEvacSteps(toolChangeTrip{position: "LINE", from: from, to: to, holdAt: "IN-STG"}))
		leg(name+"/trip, held at its source", buildToolingEvacSteps(toolChangeTrip{position: "LINE", from: from, to: to}))
		for _, at := range []string{"IN-STG", ""} {
			a := changeover.NodeAction{CoreNodeName: "LINE", SupplyOrder: &changeover.OrderSpec{Retrieve: &changeover.RetrieveOrderSpec{
				RetrieveEmpty: role == protocol.ClaimRoleProduce, DeliveryNode: "LINE", SourceNode: "IN", PayloadCode: "NEXT"}}}
			holdInbound(&a, at, "")
			leg(name+"/add, held "+heldWhere(at), legSteps(a.SupplyOrder))
		}
		kept := *to
		kept.InboundStaging, kept.KeepStagedNode = "SPOT", "SPOT"
		a := changeover.NodeAction{CoreNodeName: "LINE", SupplyOrder: &changeover.OrderSpec{Retrieve: &changeover.RetrieveOrderSpec{
			RetrieveEmpty: role == protocol.ClaimRoleProduce, DeliveryNode: "LINE", SourceNode: "IN", PayloadCode: "NEXT"}}}
		holdInbound(&a, "SPOT", spotNode(&kept))
		leg(name+"/add, held on its kept spot", legSteps(a.SupplyOrder))
	}
	for _, mode := range []protocol.SwapMode{protocol.SwapModeSingleRobot, protocol.SwapModeTwoRobot} {
		from, to := claimFor(protocol.ClaimRoleConsume, mode)
		for _, at := range []string{"IN-STG", ""} {
			c := BuildSwapChangeoverSteps(from, to, "B", "LINE")
			supply, evac := c.SupplySteps(), c.EvacSteps()
			a := changeover.NodeAction{CoreNodeName: "LINE", SupplyOrder: c.supply, EvacOrder: c.evac}
			holdInbound(&a, at, "")
			// A leg that sets nothing down on the position is not held
			// (holdComplexInbound): it is vectors.json's leg as it stands.
			if held := legSteps(a.SupplyOrder); !sameSteps(held, supply) {
				leg("tool_change/"+string(mode)+"/consume/changeover supply, held "+heldWhere(at), held)
			}
			if held := legSteps(a.EvacOrder); !sameSteps(held, evac) {
				leg("tool_change/"+string(mode)+"/consume/changeover evac, held "+heldWhere(at), held)
			}
		}
	}
	// What stands in the way on the kept spot a held trip waits at is taken off
	// it first (carryOutFirst).
	from, to := claimFor(protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot)
	trip := changeover.NodeAction{CoreNodeName: "LINE", SupplyOrder: complexSpecWithPayload("LINE", "LINE",
		buildToolingEvacSteps(toolChangeTrip{position: "LINE", from: from, to: to, holdAt: "IN-STG"}), true, "")}
	toolingChangeover{stageAt: map[string]string{"LINE": "IN-STG"},
		carryOut: map[string]string{"IN-STG": "IN"}}.carryOutFirst(&trip, map[string]bool{})
	leg("tool_change/consume/trip, clearing its kept spot first", legSteps(trip.SupplyOrder))
	round := changeover.NodeAction{CoreNodeName: "LINE"}
	setCarryoverRoundTrip(&round, "OUT-STG", from, from)
	leg("tool_change/carry-over round trip", legSteps(round.SupplyOrder))
	curtained, _ := withCurtainWaits(legSteps(round.SupplyOrder), map[string]bool{"LINE": true},
		func(n string) protocol.ComplexOrderStep { return stationWait(n, release.PurposeReady) })
	leg("tool_change/carry-over round trip, curtained", curtained)
	hold, _ := withCurtainWaits([]protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: "LINE"},
		{Action: protocol.ActionDropoff, Node: consume.ContainmentDestination},
	}, map[string]bool{"LINE": true}, func(n string) protocol.ComplexOrderStep { return stationWait(n, release.PurposeSwap) })
	leg("quality hold/off a curtained position", hold)
	return out
}

// legSteps is a spec's complex steps, or nil where the builder left none.
func legSteps(spec *changeover.OrderSpec) []protocol.ComplexOrderStep {
	if spec == nil || spec.Complex == nil {
		return nil
	}
	return spec.Complex.Steps
}

// sameSteps reports whether two legs are the same steps.
func sameSteps(a, b []protocol.ComplexOrderStep) bool {
	return reflect.DeepEqual(a, b)
}

// heldWhere names a tool change's hold: at a staging, or at the carrier's
// source ("").
func heldWhere(at string) string {
	if at == "" {
		return "at its source"
	}
	return "at staging"
}

// TestComingVectors_AreTheBuildersShapes is the Edge half of the "coming"
// agreement: the shared file is exactly what the builders write today. Core's
// docker test reads the same file over stored rows.
func TestComingVectors_AreTheBuildersShapes(t *testing.T) {
	t.Parallel()
	got, err := json.MarshalIndent(buildComingVectors(t), "", "  ")
	testutil.MustNoErr(t, err, "")
	got = append(got, '\n')
	if *updateComingVectors {
		testutil.MustNoErr(t, os.WriteFile(comingVectorsPath, got, 0o644), "")
		return
	}
	if !bytes.Equal(got, comingvectors.Raw()) {
		t.Fatalf("shared/comingvectors/vectors.json is stale against the step builders. Regenerate it:\n" +
			"  cd shingo-edge && go test ./engine/ -run TestComingVectors_AreTheBuildersShapes -update-coming-vectors\n" +
			"and run Core's TestComingVectors_CoreAgreesOverStoredRows (docker) on the new file.")
	}
}

// TestComingVectors_MoreLegsAreTheBuildersShapes holds legs.json to the
// builders as TestComingVectors_AreTheBuildersShapes holds vectors.json, so a
// leg a builder changes reaches Core's cancel census as built.
func TestComingVectors_MoreLegsAreTheBuildersShapes(t *testing.T) {
	t.Parallel()
	got, err := json.MarshalIndent(buildMoreLegs(t), "", "  ")
	testutil.MustNoErr(t, err, "")
	got = append(got, '\n')
	if *updateComingVectors {
		testutil.MustNoErr(t, os.WriteFile(moreLegsPath, got, 0o644), "")
		return
	}
	want, err := os.ReadFile(moreLegsPath)
	testutil.MustNoErr(t, err, "read legs.json")
	if !bytes.Equal(got, want) {
		t.Fatalf("shared/comingvectors/legs.json is stale against the step builders. Regenerate it:\n" +
			"  cd shingo-edge && go test ./engine/ -run TestComingVectors_MoreLegsAreTheBuildersShapes -update-coming-vectors\n" +
			"and run Core's TestCancelCensus_WhereEachBinEnds (docker) on the new file.")
	}
}

// TestComingVectors_TheEdgesReadersAgree is the Edge's readers over the shared
// files (vectors.json and legs.json): every case, stored as the Edge stores its row (storeComingVector), is
// answered at every node it names as the case says, by each of the three reads
// that ask "is a carrier coming to X" here: the live-placing SQL (store
// PlacingAt: the produce hold, Robot 3's follow-on), the SEND BACK
// line's placing fact (domain, over rows in hand) and the changeover gates'
// orderPlacesBinAtAny (over the stored steps).
func TestComingVectors_TheEdgesReadersAgree(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	e := &Engine{db: db}
	cases, err := comingvectors.Cases()
	testutil.MustNoErr(t, err, "the vectors")
	legs := moreLegs(t)
	cases = append(cases, legs...)
	for i, c := range cases {
		row := storeComingVector(t, db, i, c)
		for node, want := range c.Places {
			placing, err := db.LiveOrderPlacing(node)
			testutil.MustNoErr(t, err, c.Name+" at "+node)
			wantPlacing := orders.PlacingNone
			if want {
				wantPlacing = orders.PlacingCarrier
			}
			if placing != wantPlacing {
				t.Errorf("%s: PlacingAt %s = %v, the vectors say placing %v", c.Name, node, placing, want)
			}
			line := domain.SendBackFacts{Paired: node}
			line.OrderFacts([]orders.Order{*row}, nil)
			if line.PlacingAtOutside != want {
				t.Errorf("%s: SEND BACK's placing at %s = %v, the vectors say %v", c.Name, node, line.PlacingAtOutside, want)
			}
			if got := e.orderPlacesBinAtAny(row, []string{node}); got != want {
				t.Errorf("%s: orderPlacesBinAtAny %s = %v, the vectors say %v", c.Name, node, got, want)
			}
		}
		testutil.MustNoErr(t, db.UpdateOrderStatus(row.ID, string(protocol.StatusCancelled)), "retire "+c.Name)
	}
}

// storeComingVector writes a case's row as the Edge writes one, live: a
// complex leg as its create does (its steps and the release facts computed
// from them, orders/manager_create.go); a complex row with no steps as Core's
// projection lands it (UpsertProjection stores none); a plain order as its
// create does, with the plan Core persists when the case carries one (no Edge
// door writes a plain row's steps; the store's writer does).
func storeComingVector(t *testing.T, db *store.DB, i int, c comingvectors.Case) *orders.Order {
	t.Helper()
	typ, uuid := protocol.OrderType(c.OrderType), fmt.Sprintf("cv-%d", i)
	if typ == protocol.OrderTypeComplex && len(c.Steps) == 0 {
		_, err := orders.UpsertProjection(db.DB, orders.ProjectionRow{UUID: uuid, OrderType: typ,
			Status: string(protocol.StatusDispatched), DeliveryNode: c.DeliveryNode})
		testutil.MustNoErr(t, err, c.Name)
		row, err := db.GetOrderByUUID(uuid)
		testutil.MustNoErr(t, err, c.Name)
		return row
	}
	id, err := db.CreateOrder(uuid, typ, nil, typ == protocol.OrderTypeRetrieveEmpty, 1, c.DeliveryNode,
		"", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, c.Name)
	switch {
	case typ == protocol.OrderTypeComplex:
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(t, json.Unmarshal(c.Steps, &steps), c.Name)
		facts, err := release.FactsFromSteps(steps, "LINE").Encode()
		testutil.MustNoErr(t, err, c.Name)
		testutil.MustNoErr(t, db.UpdateOrderStepsAndFacts(id, string(c.Steps), facts), c.Name)
	case len(c.Steps) > 0:
		testutil.MustNoErr(t, db.UpdateOrderStepsJSON(id, string(c.Steps)), c.Name)
	}
	row, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, c.Name)
	return row
}

// legPrimitives are the functions that write a step or a leg's steps for
// another to compose: the single steps (buildStep, stationWait, ...) and a
// swap's or a tool change's parts. A function that calls one writes steps, as
// a function whose body names protocol.ComplexOrderStep does. A new primitive
// names the type, so it shows up in the census, and joins this list.
var legPrimitives = map[string]bool{
	"buildStep": true, "stationWait": true, "relayPickup": true, "stagingDropoff": true,
	"refillPickup": true, "liftOrFetch": true, "swapWait": true, "readyWait": true, "stageSteps": true,
	"out": true, "in": true, "singleRobot": true, "twoRobot": true, "pressIndex": true, "trip": true,
	"takeOld": true, "takeOut": true, "bringAndHold": true,
}

// legSite is a census row: the cases of vectors.json and legs.json that drive
// the legs a function writes (each a case name or a prefix of names), or why
// it writes no leg of its own.
type legSite struct {
	cases []string
	why   string
}

// legSites is every function in this package that writes or reads complex
// steps (TestComingVectors_EveryLegBuilderIsACase), by "file:func".
var legSites = map[string]legSite{
	"changeover_applier.go:createComplexFromSpec": {cases: []string{"tool_change/carry-over round trip, curtained"}},
	"changeover_planner.go:planDropAction":        {cases: []string{"release/off the line", "release/staged off the line"}},
	"changeover_tooling.go:carryOutFirst":         {cases: []string{"tool_change/consume/trip, clearing its kept spot first"}},
	"changeover_tooling.go:holdComplexInbound": {cases: []string{
		"tool_change/single_robot/consume/changeover evac, held at its source",
		"tool_change/two_robot/consume/changeover supply, held at its source",
		"tool_change/single_robot/consume/changeover evac, held at staging",
		"tool_change/two_robot/consume/changeover supply, held at staging"}},
	"changeover_tooling.go:holdInbound":           {cases: []string{"tool_change/consume/add, held", "tool_change/produce/add, held"}},
	"changeover_tooling.go:setCarryoverRoundTrip": {cases: []string{"tool_change/carry-over round trip"}},
	"material_orders.go:BuildReleaseSteps":        {cases: []string{"release/off the line"}},
	"material_orders.go:BuildSequentialBackfillSteps": {cases: []string{"sequential/consume/backfill B, standalone",
		"sequential/produce/backfill B, standalone", "sequential/consume/kept spot/backfill B, standalone"}},
	"material_orders.go:BuildSequentialRemovalSteps":      {cases: []string{"sequential/consume/steady/A", "sequential/produce/steady/A"}},
	"material_orders.go:BuildSingleSwapSteps":             {cases: []string{"single_robot/consume/steady/A", "single_robot/produce/steady/A"}},
	"material_orders.go:BuildStagedReleaseSteps":          {cases: []string{"release/staged off the line"}},
	"material_orders.go:BuildTwoRobotPressIndexSwapSteps": {cases: []string{"two_robot_press_index/consume/steady/", "two_robot_press_index/produce/steady/"}},
	"material_orders.go:BuildTwoRobotSwapSteps":           {cases: []string{"two_robot/consume/steady/", "two_robot/produce/steady/"}},
	"material_orders.go:assignSwap": {cases: []string{"single_robot/consume/no staging/changeover/A",
		"press_position/", "sequential/consume/changeover/A", "two_robot/consume/changeover/"}},
	"material_orders.go:bringAndHold":                   {cases: []string{"tool_change/consume/trip, held", "tool_change/produce/trip, held"}},
	"material_orders.go:buildPressIndexPerPositionSwap": {cases: []string{"press_position/"}},
	"material_orders.go:buildSequentialPerPositionSwap": {cases: []string{"sequential/"}},
	"material_orders.go:buildToolingEvacSteps":          {cases: []string{"tool_change/consume/trip, held", "tool_change/produce/trip, held"}},
	"material_orders.go:directTrip":                     {cases: []string{"single_robot/consume/no staging/", "two_robot/consume/no staging/"}},
	"material_orders.go:in":                             {cases: []string{"two_robot/consume/steady/A", "sequential/consume/backfill B, standalone"}},
	"material_orders.go:out":                            {cases: []string{"sequential/consume/steady/A", "two_robot/consume/steady/B"}},
	"material_orders.go:pressIndex":                     {cases: []string{"two_robot_press_index/"}},
	"material_orders.go:singleRobot":                    {cases: []string{"single_robot/"}},
	"material_orders.go:stageSteps":                     {cases: []string{"single_robot/consume/steady/A", "two_robot/consume/steady/A"}},
	"material_orders.go:swapAt": {cases: []string{"single_robot/", "two_robot/", "two_robot_press_index/",
		"sequential/", "press_position/"}},
	"material_orders.go:takeOut":                    {cases: []string{"tool_change/consume/trip, held", "release/off the line"}},
	"material_orders.go:trip":                       {cases: []string{"sequential/consume/changeover/A", "press_position/", "single_robot/consume/no staging/"}},
	"material_orders.go:twoRobot":                   {cases: []string{"two_robot/"}},
	"operator_quality_hold.go:SendBinToQualityHold": {cases: []string{"quality hold/off a curtained position"}},
	"release_creation.go:withCurtainWaits":          {cases: []string{"quality hold/off a curtained position", "tool_change/carry-over round trip, curtained"}},
	"swap_dispatch.go:buildSwapDispatchWith":        {cases: []string{"single_robot/consume/no staging/steady/A", "two_robot/consume/steady/"}},
	"material_orders.go:buildStep":                  {why: "a step, not a leg: the legs of its callers are the cases"},
	"material_orders.go:readyWait":                  {why: "a step, not a leg: the legs of its callers are the cases"},
	"material_orders.go:refillPickup":               {why: "a step, not a leg: the legs of its callers are the cases"},
	"material_orders.go:liftOrFetch":                {why: "a step, not a leg: the legs of its callers are the cases"},
	"material_orders.go:relayPickup":                {why: "a step, not a leg: the legs of its callers are the cases"},
	"material_orders.go:takeOld":                    {why: "a step, not a leg: the legs of its callers are the cases"},
	"material_orders.go:stagingDropoff":             {why: "a step, not a leg: the legs of its callers are the cases"},
	"material_orders.go:stationWait":                {why: "a step, not a leg: the legs of its callers are the cases"},
	"material_orders.go:swapWait":                   {why: "a step, not a leg: the legs of its callers are the cases"},
	"material_orders.go:needs":                      {why: "the trip's refusal: reads where the cart comes from, writes no step"},
	"changeover_spots.go:newBinWaitsAt":             {why: "reads where the new bin comes from (refillPickup's node), writes no step"},
	"flow_setup_check.go:noSpotFindings":            {why: "the flow check: reads where the carrier comes from, writes no step"},
	"flow_setup_check.go:setDownBeforeLift":         {why: "the flow check's own sketch of a retrieve, never an order"},
	"follow_on_pickup.go:pairSteps":                 {why: "reads a pair's stored steps"},
	"follow_ons.go:actionLegs":                      {why: "reads a changeover action's legs"},
	"operator_produce.go:nameRefillBin":             {why: "names the bin on a built leg's fetch, the shape unchanged"},
	"swap_leg_role.go:decodeSteps":                  {why: "reads stored steps"},
	"swap_leg_role.go:orderPlacesBinAtAny":          {why: "reads stored steps"},
	"swap_leg_role.go:orderSteps":                   {why: "reads stored steps"},
	"wiring_delivered.go:finalDropoffNode":          {why: "reads stored steps"},
}

// TestComingVectors_EveryLegBuilderIsACase is the census over the builders:
// every function here that writes complex steps (its body names
// protocol.ComplexOrderStep or calls a legPrimitive) has a row in legSites,
// naming the cases of vectors.json and legs.json that drive its legs, or why
// it writes none of its own. A new builder fails here until it is a case, and
// through legs.json Core's cancel census drives it. Every row's case names a
// case that exists, and every case is named by a row.
func TestComingVectors_EveryLegBuilderIsACase(t *testing.T) {
	t.Parallel()
	found := map[string]int{}
	funcBodies(t, ".", func(site string, n ast.Node) {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if x, ok := n.X.(*ast.Ident); ok && x.Name == "protocol" && n.Sel.Name == "ComplexOrderStep" {
				found[site]++
			}
		case *ast.CallExpr:
			var called string
			switch fun := n.Fun.(type) {
			case *ast.Ident:
				called = fun.Name
			case *ast.SelectorExpr:
				called = fun.Sel.Name
			}
			if legPrimitives[called] {
				found[site]++
			}
		}
	})
	table := make(map[string]string, len(legSites))
	for site, row := range legSites {
		table[site] = row.why + strings.Join(row.cases, ";")
		if (row.why == "") == (len(row.cases) == 0) {
			t.Errorf("%s: a row names its cases or says why it has none, not both or neither", site)
		}
	}
	checkCensus(t, "leg builder", found, table)
	for name := range legPrimitives {
		named := false
		for site := range found {
			named = named || strings.HasSuffix(site, ":"+name)
		}
		if !named {
			t.Errorf("legPrimitives names %s, which writes no step here any more: remove it", name)
		}
	}
	vectors, err := comingvectors.Cases()
	testutil.MustNoErr(t, err, "the vectors")
	legs := moreLegs(t)
	claimed := map[string]bool{}
	for site, row := range legSites {
		for _, prefix := range row.cases {
			matched := false
			for _, c := range append(vectors, legs...) {
				if strings.HasPrefix(c.Name, prefix) {
					matched, claimed[c.Name] = true, true
				}
			}
			if !matched {
				t.Errorf("%s names %q, which no case in vectors.json or legs.json is: add the case "+
					"(buildComingVectors, buildMoreLegs) or fix the row", site, prefix)
			}
		}
	}
	for _, c := range append(vectors, legs...) {
		if !claimed[c.Name] && c.OrderType == string(protocol.OrderTypeComplex) && len(c.Steps) > 0 {
			t.Errorf("case %q is named by no row of legSites: name the builder that writes it", c.Name)
		}
	}
}
