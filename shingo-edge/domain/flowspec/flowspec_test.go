package flowspec_test

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/shared/claimrules"
	"shingoedge/domain/flowspec"
)

func steadyModes() []protocol.SwapMode { return protocol.AllSwapModes() }

// TestFlowspecTablesAreTotal: every (role, mode) has an answer for every field,
// and no answer is the zero value. A consumer reading Unspecified has asked
// about a field the table does not know — and a map lookup would hand it back
// silently, which is why totality is asserted rather than assumed.
func TestFlowspecTablesAreTotal(t *testing.T) {
	t.Parallel()
	fields := flowspec.Fields()
	known := map[flowspec.Field]bool{}
	for _, f := range fields {
		known[f] = true
	}
	for _, role := range flowspec.Roles() {
		for _, mode := range steadyModes() {
			row := flowspec.Steady(role, mode)
			for _, f := range fields {
				if row[f] == flowspec.Unspecified {
					t.Errorf("Steady(%s, %s)[%s] is Unspecified", role, mode, f)
				}
			}
			for f := range row {
				if !known[f] {
					t.Errorf("Steady(%s, %s) carries %q, which Fields() does not list", role, mode, f)
				}
			}
			if len(row) != len(fields) {
				t.Errorf("Steady(%s, %s) has %d entries, Fields() has %d", role, mode, len(row), len(fields))
			}
		}
	}
	for _, f := range fields {
		if flowspec.Label(f) == string(f) {
			t.Errorf("field %q has no label", f)
		}
	}
}

// TestFlowspecReadsTheSharedTable: the Edge's names for the save rules are the
// shared table's (shared/claimrules), not a copy of it. Field and Need are the
// same types, and Steady, Fields, RoutingFields, RequiredFields and
// HasSteadyRow give claimrules' answers for both roles and every type, a name
// no type has included. A copy here would agree today and part tomorrow, and
// the other reader of the shared table would not see it (claimrules
// TestRowsAreBoundOnlyHere guards the rows themselves).
func TestFlowspecReadsTheSharedTable(t *testing.T) {
	t.Parallel()
	if reflect.TypeOf(flowspec.Field("")) != reflect.TypeOf(claimrules.Field("")) ||
		reflect.TypeOf(flowspec.Need(0)) != reflect.TypeOf(claimrules.Need(0)) {
		t.Fatal("flowspec.Field or flowspec.Need is a type of its own: alias claimrules'")
	}
	if !reflect.DeepEqual(flowspec.Fields(), claimrules.Fields()) ||
		!reflect.DeepEqual(flowspec.RoutingFields(), claimrules.RoutingFields()) {
		t.Error("flowspec's field lists are not claimrules'")
	}
	for _, role := range append(flowspec.Roles(), "") {
		for _, mode := range append(steadyModes(), "a_fifth_type", flowspec.SwapModePressPosition) {
			got, want := flowspec.Steady(role, mode), claimrules.Steady(role, mode)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Steady(%q, %q) is not claimrules.Steady's answer", role, mode)
			}
			if !reflect.DeepEqual(flowspec.RequiredFields(got), claimrules.RequiredFields(want)) {
				t.Errorf("RequiredFields(%q, %q) is not claimrules'", role, mode)
			}
			if flowspec.HasSteadyRow(mode) != claimrules.HasRow(mode) {
				t.Errorf("HasSteadyRow(%q) is not claimrules.HasRow's answer", mode)
			}
		}
	}
}

// TestFlowspecUnknownModeAnswersAsSimple pins the fallback: a mode with no
// row answers as the retired "simple" does, and Known says which it was.
func TestFlowspecUnknownModeAnswersAsSimple(t *testing.T) {
	t.Parallel()
	want := flowspec.Steady(protocol.ClaimRoleConsume, protocol.SwapModeSimple)
	for _, mode := range []protocol.SwapMode{"", "typo", flowspec.SwapModePressPosition} {
		if flowspec.Known(mode) {
			t.Errorf("Known(%q) = true", mode)
		}
		if got := flowspec.Steady(protocol.ClaimRoleConsume, mode); !reflect.DeepEqual(got, want) {
			t.Errorf("Steady(consume, %q) differs from the simple row", mode)
		}
	}
	for _, mode := range steadyModes() {
		if !flowspec.Known(mode) {
			t.Errorf("Known(%q) = false", mode)
		}
	}
}

// TestFlowspecRoleMovesOnlyTheNamedEntries: the role dimension is real but
// narrow. If another role-dependent entry appears, this names it — a silent
// role difference is how "consume and produce show different fields" becomes
// folklore.
func TestFlowspecRoleMovesOnlyTheNamedEntries(t *testing.T) {
	t.Parallel()
	for _, mode := range steadyModes() {
		consume := flowspec.Steady(protocol.ClaimRoleConsume, mode)
		produce := flowspec.Steady(protocol.ClaimRoleProduce, mode)
		var differ []flowspec.Field
		for _, f := range flowspec.Fields() {
			if consume[f] != produce[f] {
				differ = append(differ, f)
			}
		}
		// manual_swap hides the lineside threshold for BOTH roles (the loader
		// board owns the numbers), so its one role-dependent entry is auto-push.
		// Every other mode offers a produce claim its partial route, the
		// pack cap and its tolerance, and forbids both on a consume claim.
		want := []flowspec.Field{flowspec.LinesideSoftThreshold, flowspec.PartialDestination, flowspec.StrictPack, flowspec.PackTolerancePct, flowspec.HoldLimit}
		if mode == protocol.SwapModeManualSwap {
			want = []flowspec.Field{flowspec.AutoPush}
		}
		if !reflect.DeepEqual(differ, want) {
			t.Errorf("%s: role changes %v, want %v", mode, differ, want)
		}
		if consume[flowspec.LinesideSoftThreshold] != flowspec.Used || produce[flowspec.LinesideSoftThreshold] != flowspec.Unused {
			if mode != protocol.SwapModeManualSwap {
				t.Errorf("%s: lineside is %v/%v (consume/produce), want Used/Unused", mode,
					consume[flowspec.LinesideSoftThreshold], produce[flowspec.LinesideSoftThreshold])
			}
		}
	}
	// A blank role reads as consume, as UpsertClaim stores it.
	if got, want := flowspec.Steady("", protocol.SwapModeTwoRobot), flowspec.Steady(protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot); !reflect.DeepEqual(got, want) {
		t.Errorf("Steady(\"\", two_robot) differs from consume")
	}
}

// TestStrictPack_ForbiddenOnConsumeAndLoaderClaimsOnly: the pack cap is a
// produce setting and nothing else decides it. Every produce claim outside the
// loader card may carry it, whatever its swap mode (the cap is per seat and
// reads no mode); a consume claim and a loader card of either role may not.
func TestStrictPack_ForbiddenOnConsumeAndLoaderClaimsOnly(t *testing.T) {
	t.Parallel()
	for _, mode := range steadyModes() {
		for _, role := range flowspec.Roles() {
			want := flowspec.Used
			if role == protocol.ClaimRoleConsume || mode == protocol.SwapModeManualSwap {
				want = flowspec.Forbidden
			}
			if got := flowspec.Steady(role, mode)[flowspec.StrictPack]; got != want {
				t.Errorf("%s %s: strict_pack is %v, want %v", role, mode, got, want)
			}
			// The tolerance and the hold limit are read only through the cap,
			// so they are offered and forbidden exactly where the cap is.
			if got := flowspec.Steady(role, mode)[flowspec.PackTolerancePct]; got != want {
				t.Errorf("%s %s: pack_tolerance_pct is %v, want %v (strict_pack's)", role, mode, got, want)
			}
			if got := flowspec.Steady(role, mode)[flowspec.HoldLimit]; got != want {
				t.Errorf("%s %s: hold_limit is %v, want %v (strict_pack's)", role, mode, got, want)
			}
		}
	}
}

// TestFlowspecPinsKnownDisagreements asserts that the readers still disagree
// where they disagreed on 0f1c2c1f. EACH CASE MUST GO RED WHEN ITS
// DISAGREEMENT IS RESOLVED — resolving one is a behaviour change with its own
// commit, and that commit flips the case here. A pin that stayed green through
// the fix would have pinned nothing.
//
// D1, D2: the save path did not require an outbound destination for
// single_robot / two_robot, and the planner required it on the outgoing claim.
// RESOLVED: the save requires it (claim_validation.go validateSwapModeRouting);
// the planner's side is the builders' own refusal
// (engine TestChangeoverSwap_PerModeNamesTheFieldAndTheStyle).
//
// D3: sequential. Characterised: NO field-set divergence. The save path
// requires outbound destination and inbound source on every claim; the planner
// requires the first on the outgoing claim and the second on the incoming one.
// A unary validator cannot say which side, so requiring both on every claim is
// the union and is correct. Pinned as an absence. The paired position left
// both lists together (final brief 2b): with none, the position is a one-node
// line, which the save takes and the planner plans.
//
// D4 (UpsertClaim has no single_robot / sequential arm) is a store fact and is
// pinned in store/store_test.go as TestStoreStillAcceptsWhatFlowspecRefuses.
//
// D5 (RESOLVED BY DELETION): press-index staging. The planner reads the
// incoming claim's inbound staging for a staged tooling changeover and the
// composer draws both columns; Steady says Used. The disagreement was the claim
// modal's claimForbiddenFields, which cleared both at save whatever the table
// said — and U9d deleted that modal. Its replacement derives the wipe from
// Steady (composer-model.js clearForbidden), so a Used column is kept by
// construction, and the suite that pins it —
// www/testdata/static/js/pages/composer-fields.characterization.test.js, which replaced
// processes.js's — asks Steady for the expectation rather than listing fields.
// The assertion below stays: it is what keeps the two columns Used.
//
// D6: manual_swap outbound destination. Required by the store and the
// validator, HIDDEN by the editor (the loader board owns it); the stored value
// round-trips through the hidden input.
func TestFlowspecPinsKnownDisagreements(t *testing.T) {
	t.Parallel()
	for _, role := range flowspec.Roles() {
		t.Run("D1_single_robot_outbound_destination_"+string(role), func(t *testing.T) {
			// RESOLVED: save requires it, as the planner always did.
			steady := flowspec.Steady(role, protocol.SwapModeSingleRobot)[flowspec.OutboundDestination]
			if steady != flowspec.Required {
				t.Errorf("D1 reopened: Steady(%s, single_robot)[outbound_destination] = %v, want Required", role, steady)
			}
		})
		t.Run("D2_two_robot_outbound_destination_"+string(role), func(t *testing.T) {
			// RESOLVED: save requires it, as the planner always did.
			steady := flowspec.Steady(role, protocol.SwapModeTwoRobot)[flowspec.OutboundDestination]
			if steady != flowspec.Required {
				t.Errorf("D2 reopened: Steady(%s, two_robot)[outbound_destination] = %v, want Required", role, steady)
			}
		})
	}
	t.Run("D3_sequential_has_no_field_set_divergence", func(t *testing.T) {
		save := flowspec.RequiredFields(flowspec.Steady(protocol.ClaimRoleConsume, protocol.SwapModeSequential))
		var saveRouting []flowspec.Field
		for _, f := range save {
			if f != flowspec.PayloadCode {
				saveRouting = append(saveRouting, f)
			}
		}
		// The plan-time half, the builder's two fields, is the engine's
		// (needsDirectTripFields; TestChangeoverSwap_PerModeNamesTheFieldAndTheStyle).
		wantRouting := []flowspec.Field{flowspec.OutboundDestination, flowspec.InboundSource}
		if !reflect.DeepEqual(saveRouting, wantRouting) {
			t.Errorf("save-time sequential routing requirements = %v, want %v", saveRouting, wantRouting)
		}
	})
	t.Run("D5_press_index_staging_used_by_planner_shown_by_editor", func(t *testing.T) {
		row := flowspec.Steady(protocol.ClaimRoleProduce, protocol.SwapModeTwoRobotPressIndex)
		if row[flowspec.InboundStaging] != flowspec.Used || row[flowspec.OutboundStaging] != flowspec.Used {
			t.Errorf("Steady(press_index) staging = %v/%v, want Used/Used — the planner reads to-claim inbound staging (changeover_tooling.go) and the composer's wipe follows this row (composer-fields.characterization.test.js section 3)",
				row[flowspec.InboundStaging], row[flowspec.OutboundStaging])
		}
	})
	t.Run("D6_manual_swap_outbound_destination_required_but_hidden", func(t *testing.T) {
		if got := flowspec.Steady(protocol.ClaimRoleConsume, protocol.SwapModeManualSwap)[flowspec.OutboundDestination]; got != flowspec.Required {
			t.Errorf("Steady(manual_swap)[outbound_destination] = %v, want Required (the editor hides the group — see composer-fields.characterization.test.js D6)", got)
		}
	})
}

// TestFlowspecRoutingFieldsOrder pins the save-time finding order the same
// way: single_robot reports inbound before outbound staging, sequential
// reports destination, source (the paired position is not required since
// final brief 2b).
func TestFlowspecRoutingFieldsOrder(t *testing.T) {
	t.Parallel()
	want := []flowspec.Field{flowspec.InboundStaging, flowspec.OutboundStaging, flowspec.PairedCoreNode, flowspec.OutboundDestination, flowspec.InboundSource}
	if got := flowspec.RoutingFields(); !reflect.DeepEqual(got, want) {
		t.Fatalf("RoutingFields() = %v, want %v", got, want)
	}
	if got := flowspec.Fields()[:len(want)]; !reflect.DeepEqual(got, want) {
		t.Fatalf("Fields() does not open with the routing fields: %v", got)
	}
	seq := flowspec.RequiredFields(flowspec.Steady(protocol.ClaimRoleConsume, protocol.SwapModeSequential))
	if want := []flowspec.Field{flowspec.OutboundDestination, flowspec.InboundSource, flowspec.PayloadCode}; !reflect.DeepEqual(seq, want) {
		t.Errorf("RequiredFields(sequential) = %v, want %v", seq, want)
	}
}

// TestFlowspecExportIsDeterministic: render twice, assert equal, and assert
// the rendering never carries an Unspecified need. Random values, time and
// map ordering all fail the first assertion; a hole in the table fails the
// second.
func TestFlowspecExportIsDeterministic(t *testing.T) {
	t.Parallel()
	a, err := flowspec.ExportJSON()
	if err != nil {
		t.Fatal(err)
	}
	b, err := flowspec.ExportJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("two renderings differ")
	}
	if strings.Contains(string(a), `: ""`) {
		t.Error("export carries an Unspecified need (rendered as an empty string)")
	}
	if !bytes.HasSuffix(a, []byte("\n")) || bytes.Contains(a, []byte("\r")) {
		t.Error("export must end with one LF and carry no CR")
	}
}

// TestFacts_EveryConfigurableTypeHasARow (brief M, M5): every configurable
// swap type has a row of facts and save rules of its own, so none is silently
// read as the retired "simple" (Steady's answer for a type with no row). A
// name no type has has neither.
func TestFacts_EveryConfigurableTypeHasARow(t *testing.T) {
	t.Parallel()
	for _, m := range protocol.ConfigurableSwapModes() {
		if _, ok := flowspec.FactsOf(m); !ok {
			t.Errorf("%s has no facts row: give it one in flowspec's factsTable", m)
		}
		if !flowspec.HasSteadyRow(m) {
			t.Errorf("%s has no save rules of its own: Steady reads it as the retired simple row", m)
		}
	}
	if _, ok := flowspec.FactsOf("a_fifth_type"); ok || flowspec.HasSteadyRow("a_fifth_type") {
		t.Error("a name no type has reads as having a facts row or save rules")
	}
}

// TestFacts_AgreeWithTheSaveRules: the facts and the save rules are two
// statements about each type, and where both speak of one field they agree,
// for both roles: a second position is named (its paired field Required); an
// A/B partner may be named and need not be (Used: a one-node line); a type
// with neither names no partner; the next bin moves forward only from a second
// position; parking the old bin needs both stagings (Required); a robot waiting
// under the new bin is a staging the save lets be blank (Used).
func TestFacts_AgreeWithTheSaveRules(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, m := range protocol.ConfigurableSwapModes() {
			f, _ := flowspec.FactsOf(m)
			row := flowspec.Steady(role, m)
			paired := row[flowspec.PairedCoreNode]
			named := paired == flowspec.Required || paired == flowspec.Used
			if f.SecondPosition && paired != flowspec.Required {
				t.Errorf("%s/%s works a second position, and the save lets its paired field be %s", role, m, paired)
			}
			if f.ABPartner && paired != flowspec.Used {
				t.Errorf("%s/%s may have an A/B partner, and the save says its paired field is %s, want Used", role, m, paired)
			}
			if !f.SecondPosition && !f.ABPartner && named {
				t.Errorf("%s/%s has no second position and no partner, and the save takes a paired name (%s)", role, m, paired)
			}
			if f.FeedsForward && !f.SecondPosition {
				t.Errorf("%s/%s feeds the line forward with no second position", role, m)
			}
			// A type that parks the old bin uses both stagings, both or neither
			// (No staging is the direct trip, brief M answer 2; the rule is
			// domain.SingleRobotStagingRefusal).
			if stagings := row[flowspec.InboundStaging] == flowspec.Used && row[flowspec.OutboundStaging] == flowspec.Used; f.ParksOldBin && !stagings {
				t.Errorf("%s/%s parks the old bin, and the save does not use both stagings", role, m)
			}
			if f.WaitsUnderNewBin && row[flowspec.InboundStaging] != flowspec.Used {
				t.Errorf("%s/%s may wait under the new bin, and its inbound staging is %s, want Used (blank is No staging)",
					role, m, row[flowspec.InboundStaging])
			}
		}
	}
}

// TestStagingReads_AgreeWithTheSaveRules: what reads each staging field (the
// one answer every setup screen asks, the owner's fifth answers rule 3 with his
// sixth answers item 1) agrees with the save rules for both roles: a field with
// a reader is one the save lets the claim carry (Used or Required), and a
// field the save forbids has no reader. Each type's row is the ruling's table:
// a 1-Robot Swap's two stagings are its swap's; a 2-Robot Swap's inbound
// staging is its swap's; an Index Swap's inbound staging and its paired
// position's pick are read by a tool change bringing it in; a Sequential A/B's
// inbound staging by a tool change; the outbound staging of every type but the
// 1-Robot Swap by the carry-over Out and back alone (the owner's seventh
// answers, A2). The Document carries the table for the screens.
func TestStagingReads_AgreeWithTheSaveRules(t *testing.T) {
	t.Parallel()
	stagings := []flowspec.Field{flowspec.InboundStaging, flowspec.OutboundStaging, flowspec.ChangeoverPairedStaging}
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, m := range protocol.ConfigurableSwapModes() {
			row, reads := flowspec.Steady(role, m), flowspec.StagingReads(m)
			for _, f := range stagings {
				need, read := row[f], reads[f]
				if read != "" && need != flowspec.Used && need != flowspec.Required {
					t.Errorf("%s/%s: %s is read by %q, and the save says %s", role, m, f, read, need)
				}
				if need == flowspec.Forbidden && read != "" {
					t.Errorf("%s/%s: %s is forbidden, and something reads it (%q)", role, m, f, read)
				}
			}
		}
	}
	want := map[protocol.SwapMode]map[flowspec.Field]flowspec.StagingRead{
		protocol.SwapModeSingleRobot: {flowspec.InboundStaging: flowspec.StagingReadBySwap, flowspec.OutboundStaging: flowspec.StagingReadBySwap},
		protocol.SwapModeTwoRobot: {flowspec.InboundStaging: flowspec.StagingReadBySwap,
			flowspec.OutboundStaging: flowspec.StagingReadByCarryOver},
		protocol.SwapModeTwoRobotPressIndex: {flowspec.InboundStaging: flowspec.StagingReadByToolChange,
			flowspec.ChangeoverPairedStaging: flowspec.StagingReadByToolChange, flowspec.OutboundStaging: flowspec.StagingReadByCarryOver},
		protocol.SwapModeSequential: {flowspec.InboundStaging: flowspec.StagingReadByToolChange,
			flowspec.OutboundStaging: flowspec.StagingReadByCarryOver},
	}
	for m, w := range want {
		if got := flowspec.StagingReads(m); !reflect.DeepEqual(got, w) {
			t.Errorf("%s reads its stagings as %v, want the ruling's %v", m, got, w)
		}
	}
	if got := flowspec.Export().StagingRead; !reflect.DeepEqual(got, want) {
		t.Errorf("the Document's staging_read is %v, want %v", got, want)
	}
}
