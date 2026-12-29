package engine

// release_census_test.go: who sends, who calls, who creates, who waits. The
// release layer's failures share one mechanism, a door nobody listed (a
// curtain on the doors its author had in mind, missing the automatic re-fires;
// a line-pull guard on one door, the sim walking in through a third). A census
// cannot say whether a door is right, but it makes a new door impossible to add
// without deciding what it is: each table is the complete set, a call site not
// in its table fails, and so does a row with no call site left. It reads the
// package's own source with go/ast (call sites by the called function's name,
// attributed to their enclosing function), so a renamed helper or a moved call
// is caught as a new one is.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// callSites returns, for every non-test file in dir, the functions that call
// any function whose name matches want, as "file:func" -> number of calls.
func callSites(t *testing.T, dir string, want *regexp.Regexp) map[string]int {
	t.Helper()
	out := map[string]int{}
	funcBodies(t, dir, func(site string, n ast.Node) {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return
		}
		var called string
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			called = fun.Name
		case *ast.SelectorExpr:
			called = fun.Sel.Name
		}
		if want.MatchString(called) {
			out[site]++
		}
	})
	return out
}

// funcBodies calls visit with every node of every function body in the
// non-test files of dir, and the function's site, "file:func".
func funcBodies(t *testing.T, dir string, visit func(site string, n ast.Node)) {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			site := name + ":" + fn.Name.Name
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				visit(site, n)
				return true
			})
		}
	}
}

// checkCensus compares the call sites found against the table, both ways.
func checkCensus(t *testing.T, what string, found map[string]int, table map[string]string) {
	t.Helper()
	var missing, stale []string
	for site := range found {
		if _, ok := table[site]; !ok {
			missing = append(missing, site)
		}
	}
	for site := range table {
		if _, ok := found[site]; !ok {
			stale = append(stale, site)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	for _, s := range missing {
		t.Errorf("%s: %s is not in the census — decide what it is and add it with its reason", what, s)
	}
	for _, s := range stale {
		t.Errorf("%s: %s is in the census but no longer calls — remove the row", what, s)
	}
}

// releaseEnvelopeSenders are the functions that put an OrderRelease envelope on
// the outbox (orders.Manager.ReleaseOrder / ReleaseOrderWithDisposition). Every
// release reaches Core through one of these, so every gate has to stand in
// front of all of them.
var releaseEnvelopeSenders = map[string]string{
	"release_commit.go:applyLeg":                     "the trunk's plain releases: no process node, no claim, produce role",
	"release_commit.go:releaseOrderDropFastPath":     "a drop-situation evac: disposition straight through",
	"release_commit.go:releaseOrderWithFullLineside": "the lineside release, after capture, finalize, task state and flush",
}

// releaseTrunkCallers are the callers of the act every release runs through —
// runAct, and its door-facing name ReleaseOrderWithLineside — and whose act
// each one carries.
var releaseTrunkCallers = map[string]string{
	"release_doors.go:ReleaseOrderWithLineside":    "operator: the per-order click (door 2)",
	"release_doors.go:ReleaseStagedOrders":         "operator: the pair click's two legs, one act (door 1)",
	"release_doors.go:releaseChangeoverWaitScoped": "operator: the changeover sweep and per-node click, one act (doors 5 and 6)",
	"release_doors.go:fireIntents":                 "the intent worker: a node's held intents, re-planned on a wake",
	"sim_operator.go:release":                      "sim: the auto-operator's per-order arm, and the changeover's purposed release where the tile shows one (-tags sim)",
}

// releasePlanCallers are the callers of the gate table's plans. Every one is a
// door in release_doors.go: a decision taken anywhere else is a door with its
// own gates, which is the failure the layer exists to make impossible.
var releasePlanCallers = map[string]string{
	"release_doors.go:runAct":                      "every act's legs (PlanAct: scope, the trunk, G1, G3, G6, G7)",
	"release_doors.go:ReleaseStagedOrders":         "door 1's own gates (PlanPair)",
	"release_doors.go:releaseChangeoverWaitScoped": "doors 5 and 6's tasks (PlanChangeover)",
	"release_doors.go:releaseNodeWithClaim":        "door 3 (PlanMaterial)",
}

// orderCreationSites are the functions that create an order at the Edge. A
// creation that carries a bin across a curtained node without a station wait is
// a release nobody can gate (the no-wait population); this is where the next
// one shows up.
var orderCreationSites = map[string]string{
	"api_retrieve.go:createRetrieveDirect":            "API retrieve, direct arm",
	"changeover_applier.go:createComplexFromSpec":     "changeover plan: complex legs (the planner's waits; S7 adds one before the per-position swap's pickup)",
	"changeover_applier.go:createRetrieveFromSpec":    "changeover plan: simple retrieves (no steps)",
	"loader_outbound_guard.go:fileLoadedOutbound":     "loader outbound move, filed at the LOAD (no wait)",
	"operator_bin_ops.go:createUnloaderEmptyOut":      "unloader empty-out (no wait)",
	"operator_produce.go:applyProduceEmptyLine":       "produce REQUEST and REQUEST EMPTY BIN: an empty to a line Core reports bare (no wait: a drop finishes)",
	"operator_produce.go:createClearsThenPrimes":      "every request button: a press's chain ahead of its swap, a named-bin move of a wrong carrier to the outbound (no wait: it lifts at a dependent position, never while a leg places there)",
	"operator_produce.go:carrierToPosition":           "a carrier to a position other than the line, a prime to a bare dependent position or a keep-staged refill: a plain retrieve from the inbound source (no wait: a drop finishes, at a position no operator stands at)",
	"operator_produce.go:dispatchPairedLeg":           "produce REQUEST: a paired leg",
	"operator_send_back.go:SendBack":                  "SEND BACK: the outside cart by name to the outbound, and tops & bottoms to the outside (no wait: the operator's tap is the release, and a drop finishes)",
	"keep_staged_spot.go:returnSpare":                 "keep-staged spot: a wrong or unwanted spare back to its inbound source (no wait)",
	"changeover_cancel_park.go:clearStrandedPark":     "single-robot REQUEST: a bin left on outbound staging after a cancel, on to the outbound destination (no wait)",
	"changeover_cancel_park.go:finishParkedTrips":     "changeover cancel: the line's bin an aborted leg parked on staging, on to that leg's destination, and the incoming bin its stage left, back to its source (no wait)",
	"operator_quality_hold.go:RecallContainedPayload": "quality: recall a contained payload",
	"operator_quality_hold.go:ReleaseFromContainment": "quality: release from containment (a creation, not a release door)",
	"operator_quality_hold.go:SendBinToQualityHold":   "quality: send a bin to hold (a wait in front of a curtained pickup, S7)",
	"operator_stations.go:applyConsumePlan":           "consume REQUEST: the swap legs (the builders' waits)",
	"release_commit.go:commitMaterial":                "Material page RELEASE (door 3): a move created at the release",
	"operator_window_pullback.go:PullFromMarket":      "loader window: pull from market",
	"sequential_backfill.go:ensureSequentialBackfill": "sequential backfill B, made at Order A's release at the line (no wait: a drop finishes, S7)",
}

// stationWaitSites are the step builders that place a station-owned wait.
var stationWaitSites = map[string]string{
	"changeover_applier.go:createComplexFromSpec":   "S7: the per-position swap's pickup at a curtained position (system-created)",
	"operator_quality_hold.go:SendBinToQualityHold": "S7: the hold's pickup on a curtained node (the operator's press)",
	"changeover_tooling.go:holdComplexAtSource":     "tooling: the hold at a position's source, in front of its pickup, where it has no spot",
	"changeover_tooling.go:holdComplexInbound":      "tooling: the staging hold before a leg sets its bin on a press position",
	"changeover_tooling.go:holdInbound":             "tooling: the hold on an Add's retrieve, at its staging or its source",
	"changeover_tooling.go:holdSpareInbound":        "tooling: an Add's hold on its own kept spot, holding the spare it lifted there",
	"changeover_tooling.go:setCarryoverRoundTrip":   "tooling: the carried-over bin's return hold",
	"material_orders.go:swapWait":                   "the normal swap's every wait, through swap.wait: at the line, where the new bin waits, the press's front and back (the Swap release)",
	"material_orders.go:readyWait":                  "a changeover's every wait and the drop's, through swap.wait: the same places (Ready)",
	"material_orders.go:bringAndHold":               "the tool change's trip: the Tooling done hold at staging, or at its source",
}

func TestReleaseEnvelopeSendersAreCensused(t *testing.T) {
	t.Parallel()
	found := callSites(t, ".", regexp.MustCompile(`^ReleaseOrder(WithDisposition)?$`))
	checkCensus(t, "envelope sender", found, releaseEnvelopeSenders)
}

func TestReleaseTrunkCallersAreCensused(t *testing.T) {
	t.Parallel()
	found := callSites(t, ".", regexp.MustCompile(`^(ReleaseOrderWithLineside|runAct)$`))
	checkCensus(t, "trunk caller", found, releaseTrunkCallers)
}

func TestReleasePlanCallersAreCensused(t *testing.T) {
	t.Parallel()
	found := callSites(t, ".", regexp.MustCompile(`^Plan(Act|Leg|Pair|Changeover|Material|Flip)$`))
	checkCensus(t, "plan caller", found, releasePlanCallers)
}

// TestReleaseDoorsDecideNothing holds release_doors.go to being adapters: no
// refusal is constructed there (the plans construct every one), and nothing
// is read or written there directly (the loader reads, the commit writes).
func TestReleaseDoorsDecideNothing(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("release_doors.go")
	testutil.MustNoErr(t, err, "read release_doors.go")
	for _, banned := range []string{"fmt.Errorf(", "errors.New(", "Error{", "e.db.", "e.orderMgr.", "e.coreClient.", "e.plcMgr."} {
		if strings.Contains(string(src), banned) {
			t.Errorf("release_doors.go contains %q: a door builds its act, loads, plans and commits — "+
				"a refusal belongs in a plan (package release), a read in release_load.go, an effect in release_commit.go", banned)
		}
	}
}

func TestOrderCreationSitesAreCensused(t *testing.T) {
	t.Parallel()
	found := callSites(t, ".", regexp.MustCompile(`^Create\w*Order\w*$`))
	checkCensus(t, "order creation", found, orderCreationSites)
}

func TestStationWaitSitesAreCensused(t *testing.T) {
	t.Parallel()
	found := callSites(t, ".", regexp.MustCompile(`^stationWait$`))
	checkCensus(t, "station wait", found, stationWaitSites)
}

// TestStationWaitsNameAPurpose: every station wait a builder places names its
// purpose with a release.Purpose constant (the closed set), never a computed
// value or a literal, so the button that releases it and the act that covers
// it are decided where the wait is written.
func TestStationWaitsNameAPurpose(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read dir")
	consts := map[string]bool{"PurposeSwap": true, "PurposeReady": true, "PurposeToolingDone": true}
	calls := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Clean(name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "stationWait" {
				return true
			}
			calls++
			sel, ok := call.Args[len(call.Args)-1].(*ast.SelectorExpr)
			pkg, pok := func() (*ast.Ident, bool) {
				if !ok {
					return nil, false
				}
				id, ok := sel.X.(*ast.Ident)
				return id, ok
			}()
			if !ok || !pok || pkg.Name != "release" || !consts[sel.Sel.Name] {
				t.Errorf("%s: stationWait must name a release.Purpose constant (release.PurposeSwap, PurposeReady, PurposeToolingDone)",
					fset.Position(call.Pos()))
			}
			return true
		})
	}
	if calls == 0 {
		t.Fatal("no stationWait calls found")
	}
}

// countRuleCallers are the functions that ask the count rule for an outcome
// (protocol.Stroke, protocol.Release): every stroke's and every release's
// decision is one of these, so a draw recorded at them carries all of them.
var countRuleCallers = map[string]string{
	"wiring_counter_delta.go:heldForItsPart": "the walk: a share of another part than the cart's goes to the ledger, before the pile",
	"wiring_counter_delta.go:holdHeldTick":   "the walk: a part no one style makes, its draw to the ledger",
	"wiring_counter_delta.go:chargeOrHold":   "the produce seat's stroke, once per attempt",
	"consume_stroke.go:chargeOrLogOnce":      "the consume seat's stroke, once per attempt",
	"consume_stroke.go:cartOfThePart":        "a consume cart of the stroke's part, for a reader outside the stroke",
	"release_commit.go:declaredFull":         "the produce finalize: what the RELEASE declares",
}

// countRuleSeatStep are the seat step's functions: the walk, the seat arms and
// their writers, and the release's declaration. They read the rule's input and
// outcome, never the seat or the claim's settings themselves, so nothing is
// decided beside the rule. The inputs are read in count_rule_input.go.
var countRuleSeatStep = []string{
	"wiring_counter_delta.go:walkTick", "wiring_counter_delta.go:heldForItsPart", "wiring_counter_delta.go:holdHeldTick",
	"wiring_counter_delta.go:fallThrough", "wiring_counter_delta.go:handleConsumeTick",
	"wiring_counter_delta.go:handleProduceTick", "wiring_counter_delta.go:handleABFallthrough",
	"wiring_counter_delta.go:applyHoldAndReplay", "wiring_counter_delta.go:chargeOrHold",
	"wiring_counter_delta.go:chargeBound", "wiring_counter_delta.go:holdStroke",
	"wiring_counter_delta.go:chargeStrict", "wiring_counter_delta.go:strictWrite",
	"produce_hold.go:dropPileAndLogTick", "produce_hold.go:throwAway",
	"consume_stroke.go:chargeOrLog", "consume_stroke.go:chargeOrLogOnce", "release_commit.go:declaredFull",
}

// countRuleFields are the seat's fields and the claim's counting settings: a
// seat-step function reads none of them. A call of the same name is the
// rule's own (protocol.CountSettings.StrictPack) and is not a read.
var countRuleFields = map[string]bool{
	"ActiveBinID": true, "HoldStopped": true, "PendingUOPDelta": true, "PendingUOPPayload": true,
	"RemainingUOPCached": true, "LinesidePayloadCode": true, "LinesideSource": true,
	"LinesidePayloadKnown": true, "UOPCapacity": true, "StrictPack": true, "HoldLimit": true, "PackTolerancePct": true,
}

// countRuleDeciders are the seat's readers and the deciders the rule replaced
// or now answers for: a seat-step function names none of them.
var countRuleDeciders = map[string]bool{
	"PartRecorded": true, "carrierGone": true, "AllowedPayloads": true,
	"StrictPackApplies": true, "CappedPack": true, "HoldCap": true, "PackTolerance": true,
	"DeclaresFullAt": true, "ReleaseFullAt": true, "ReleaseShort": true,
	"strictPackFor": true, "holdCap": true, "betweenBins": true, "holdIsOf": true, "claimTakes": true,
	"recordedOtherPart": true, "cartOfThePart": true,
}

func TestCountRuleCallersAreCensused(t *testing.T) {
	t.Parallel()
	found := callSites(t, ".", regexp.MustCompile(`^(Stroke|Release)$`))
	checkCensus(t, "count rule caller", found, countRuleCallers)
}

// TestCountRule_TheSeatStepDecidesOnlyThroughTheRule: the seat step takes a
// stroke's and a release's outcome from the count rule. None of its functions
// reads a seat field, a counting setting or a replaced decider; the inputs are
// read in count_rule_input.go, once, so a draw can record what it was decided
// on. Every listed function must still exist, so a rename cannot drop it.
func TestCountRule_TheSeatStepDecidesOnlyThroughTheRule(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	read := map[string][]string{}
	called := map[*ast.Ident]bool{} // a call's name is visited after its call
	funcBodies(t, ".", func(site string, n ast.Node) {
		seen[site] = true
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				called[sel.Sel] = true
			}
		case *ast.Ident:
			if countRuleDeciders[n.Name] || (countRuleFields[n.Name] && !called[n]) {
				read[site] = append(read[site], n.Name)
			}
		}
	})
	for _, site := range countRuleSeatStep {
		if !seen[site] {
			t.Errorf("%s is not in the tree: take it off countRuleSeatStep, or name what replaced it", site)
			continue
		}
		if names := read[site]; len(names) > 0 {
			t.Errorf("%s reads %v: the seat step decides through the count rule (protocol.Stroke, protocol.Release); "+
				"read the input in count_rule_input.go and switch on the outcome", site, names)
		}
	}
}
