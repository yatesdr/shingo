package engine

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/scenefixtures"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine/changeover"
	"shingoedge/internal/testdb"
	"shingoedge/orders"
	"shingoedge/service"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// flow_compose_test.go — PreviewFlow, SaveFlow, FlowFingerprint, and the
// parity pin: a draft previewed through the seam and the same flow previewed
// after it was saved are the same preview.

// fakeFlowPoster is the Core preflight endpoint, in memory.
type fakeFlowPoster struct {
	missing []string
	absent  []string
	err     error
	asked   []string
}

func (f *fakeFlowPoster) Available() bool { return true }
func (f *fakeFlowPoster) PreflightInventory(payloads []string) (*service.PreflightCoreResult, error) {
	f.asked = append([]string(nil), payloads...)
	if f.err != nil {
		return nil, f.err
	}
	return &service.PreflightCoreResult{Missing: f.missing, Absent: f.absent}, nil
}

// flowState is everything a preview must leave alone and a refused save
// must not touch: the claim rows (with their updated_at), the outbox, the
// process nodes and the orders.
type flowState struct {
	claims     []processes.NodeClaim
	outboxRows int
	nodeRows   int
	orderRows  int
}

func snapshotFlowState(t *testing.T, db *store.DB, styleIDs ...int64) flowState {
	t.Helper()
	var s flowState
	for _, id := range styleIDs {
		claims, err := db.ListStyleNodeClaims(id)
		testutil.MustNoErr(t, err, "list claims")
		s.claims = append(s.claims, claims...)
	}
	count := func(table string) int {
		var n int
		testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM `+table).Scan(&n), "count "+table)
		return n
	}
	s.outboxRows, s.nodeRows, s.orderRows = count("outbox"), count("process_nodes"), count("orders")
	return s
}

func cellsOf(t *testing.T, db *store.DB, styleID int64) []domain.FlowCell {
	t.Helper()
	claims, err := db.ListStyleNodeClaims(styleID)
	testutil.MustNoErr(t, err, "list claims")
	out := make([]domain.FlowCell, 0, len(claims))
	for _, c := range claims {
		out = append(out, domain.Collapse(c))
	}
	return out
}

// seedFlowScenario is a process the composer can work on today: every claim
// in a configurable mode and valid under the store and the validator. From
// (active) runs FLOW-SWAP/PART-OLD, FLOW-SAME/PART-SAME, FLOW-GONE/PART-GONE;
// to runs FLOW-SWAP/PART-NEW, FLOW-SAME/PART-SAME, FLOW-ADD/PART-ADD. So a
// changeover swaps one node, leaves one alone, drops one and adds one.
func seedFlowScenario(t *testing.T, db *store.DB) (processID, fromStyleID, toStyleID int64) {
	t.Helper()
	var err error
	processID, err = db.CreateProcess("FLOW-PROC", "flow composer", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	for i, name := range []string{"FLOW-SWAP", "FLOW-SAME", "FLOW-GONE", "FLOW-ADD"} {
		id, err := db.CreateProcessNode(processes.NodeInput{ProcessID: processID, CoreNodeName: name, Code: name, Name: name, Sequence: i + 1, Enabled: true})
		testutil.MustNoErr(t, err, "create node "+name)
		db.EnsureProcessNodeRuntime(id)
	}
	fromStyleID, err = db.CreateStyle("FLOW-FROM", "", processID)
	testutil.MustNoErr(t, err, "create from style")
	toStyleID, err = db.CreateStyle("FLOW-TO", "", processID)
	testutil.MustNoErr(t, err, "create to style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &fromStyleID), "set active style")
	claim := func(styleID int64, node, payload string) {
		_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: styleID, CoreNodeName: node, Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
			PayloadCode: payload, InboundStaging: "FLOW-STG", InboundSource: "FLOW-SRC", OutboundDestination: "FLOW-DST",
		})
		testutil.MustNoErr(t, err, "claim "+node)
	}
	claim(fromStyleID, "FLOW-SWAP", "PART-OLD")
	claim(fromStyleID, "FLOW-SAME", "PART-SAME")
	claim(fromStyleID, "FLOW-GONE", "PART-GONE")
	claim(toStyleID, "FLOW-SWAP", "PART-NEW")
	claim(toStyleID, "FLOW-SAME", "PART-SAME")
	claim(toStyleID, "FLOW-ADD", "PART-ADD")
	return processID, fromStyleID, toStyleID
}

// TestPreviewFlow_NeverWrites: a preview cancels nothing, clears nothing,
// enqueues nothing and creates no row — with a queued order sitting at the
// very node the changeover would touch, which is what Start would cancel.
// Asked for its steady state (Steps) too: that is builders over the draft.
func TestPreviewFlow_NeverWrites(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, fromStyleID, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)
	queued := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-preview", "PART-OLD", orders.StatusQueued)
	before := snapshotFlowState(t, db, fromStyleID, toStyleID)

	for _, steps := range []bool{false, true} {
		preview, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{ToStyleID: toStyleID, Cells: cellsOf(t, db, toStyleID), Steps: steps})
		testutil.MustNoErr(t, err, "preview")
		if preview.Orders() == 0 || len(preview.Actions) == 0 {
			t.Fatalf("steps %v: preview planned nothing: %+v", steps, preview)
		}
		if got := reloadStatus(t, db, queued); got != orders.StatusQueued {
			t.Errorf("steps %v: the queued order is %s after a preview; a preview cancels nothing", steps, got)
		}
		if after := snapshotFlowState(t, db, fromStyleID, toStyleID); !reflect.DeepEqual(after, before) {
			t.Errorf("steps %v: a preview changed stored state:\n before %+v\n after  %+v", steps, before, after)
		}
		if preview.Fingerprint == "" || len(preview.Unresolved) != 0 || preview.Preflight.State != FlowPreflightUnchecked {
			t.Errorf("steps %v: preview shape: fingerprint %q, unresolved %v, preflight %+v", steps, preview.Fingerprint, preview.Unresolved, preview.Preflight)
		}
		if got := len(preview.Steady); (got > 0) != steps {
			t.Errorf("steps %v: %d steady cells; the steady state is there when asked for and only then", steps, got)
		}
	}
}

// TestPreviewFlow_ZeroOrdersIsRefusedByName: a flow that changes nothing is
// a *FlowNoOrdersError carrying the preview, not a 200 with an empty list.
func TestPreviewFlow_ZeroOrdersIsRefusedByName(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, toStyleID := seedNoChangeScenario(t, db)
	eng := testEngine(t, db)

	preview, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{ToStyleID: toStyleID, Cells: cellsOf(t, db, toStyleID)})
	var noOrders *FlowNoOrdersError
	if !errors.As(err, &noOrders) {
		t.Fatalf("err = %v, want *FlowNoOrdersError", err)
	}
	if noOrders.Preview == nil || preview == nil || preview.Orders() != 0 {
		t.Errorf("the refusal must carry the preview with order_count 0: %+v", noOrders.Preview)
	}
	if noOrders.Error() == "" {
		t.Error("the refusal names no reason")
	}
}

// TestPreviewFlow_RefusesInTheSeamsWords: an active changeover is refused with
// the sentinel the desktop preview uses.
//
// THE RUNNING STYLE IS NOT ON THIS LIST ANY MORE (owner ruling R3,
// 2026-09-12); see TestPreviewFlow_RunningStyleIsValidatedAndNotPlanned.
func TestPreviewFlow_RefusesInTheSeamsWords(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)

	eng.wireEventHandlers()
	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	_, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{ToStyleID: toStyleID})
	if !errors.Is(err, ErrChangeoverActive) {
		t.Errorf("active changeover: err = %v, want ErrChangeoverActive", err)
	}
}

// TestPreviewFlow_RunningStyleIsValidatedAndNotPlanned pins owner ruling R3:
// a preview of the style on the press answers with findings and a fingerprint
// and NO count — absent, not zero, because zero is the blocked bar's answer
// and a running style whose saved changes land at the next changeover is not
// blocked.
func TestPreviewFlow_RunningStyleIsValidatedAndNotPlanned(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, fromStyleID, _, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)

	preview, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{
		ToStyleID: fromStyleID, Cells: cellsOf(t, db, fromStyleID),
	})
	testutil.MustNoErr(t, err, "preview of the running style")
	if preview.OrderCount != nil {
		t.Errorf("order_count = %d on the running style; it must be ABSENT — nothing was planned", *preview.OrderCount)
	}
	if !preview.Running {
		t.Error("the preview does not say it is the running style, so the bar cannot tell it from a preview that failed to plan")
	}
	if len(preview.Actions) != 0 {
		t.Errorf("actions = %+v on the running style; no changeover was planned", preview.Actions)
	}
	if preview.Fingerprint == "" {
		t.Error("no fingerprint: the save that follows has nothing to be judged against")
	}
	// The same rows, previewed while NOT running, give the same fingerprint —
	// what a save is judged against is the stored rows and not the press.
	other, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{
		ToStyleID: fromStyleID, Cells: cellsOf(t, db, fromStyleID),
	})
	testutil.MustNoErr(t, err, "second preview")
	if other.Fingerprint != preview.Fingerprint {
		t.Errorf("fingerprint moved between two previews of the same rows: %q then %q", preview.Fingerprint, other.Fingerprint)
	}
}

// TestPreviewFlow_AbsentCellsAreDrops: a request carries the WHOLE flow, so a
// stored claim it leaves out is a deletion and its node plans as a drop.
//
// THERE IS NO PARTIAL MODE ANY MORE. replace_all existed as a `false` nobody
// set — all six producers sent true — and it was the one path on which the
// preview and the save that followed it validated different sets: a partial
// preview validated the carried claims the save would never touch, so a draft
// could preview clean and save a flow nobody had previewed.
func TestPreviewFlow_AbsentCellsAreDrops(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, toStyleID := seedMultiNodeScenario(t, db)
	eng := testEngine(t, db)
	var swapOnly []domain.FlowCell
	for _, c := range cellsOf(t, db, toStyleID) {
		if c.CoreNodeName == "NODE-SWAP" {
			swapOnly = append(swapOnly, c)
		}
	}
	situations := func(p *FlowPreview) map[string]string {
		out := map[string]string{}
		for _, a := range p.Actions {
			out[a.CoreNodeName] = a.Situation
		}
		return out
	}

	whole, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{ToStyleID: toStyleID, Cells: swapOnly})
	testutil.MustNoErr(t, err, "whole-flow preview")
	if got := situations(whole); got["NODE-UNCHANGED"] != "drop" || got["NODE-ADD"] != "" {
		t.Errorf("situations = %v; NODE-UNCHANGED's claim is gone (drop) and NODE-ADD never arrives", got)
	}

	// AND AN EMPTY REQUEST IS AN EMPTY FLOW, not "leave it alone". This is the
	// sharp edge of the whole-flow rule and it is the honest reading: the
	// picture IS the flow, so a picture with nothing on it is a style with no
	// flow. Worth its own assertion because the old default was the opposite.
	empty, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{ToStyleID: toStyleID})
	testutil.MustNoErr(t, err, "empty preview")
	for node, sit := range situations(empty) {
		if sit != "drop" {
			t.Errorf("an empty request planned %s as %q; every stored claim is a drop", node, sit)
		}
	}
}

// TestPreviewFlow_PreflightStates: unchecked without Core, ok and missing
// with it — and a failing Core call is unchecked, never a failed preview.
//
// AND UNCHECKED WHENEVER THE CALLER DID NOT ASK (owner, 2026-09-13). The
// preflight is one Core HTTP call, and the composer previews every 400 ms
// while a flow is edited; only the confirm sheet reads the answer, and the
// desktop never reads it at all. So Preflight on the request is what makes
// the call, and every other preview gets the unchecked state that already
// existed for "Core could not be asked".
func TestPreviewFlow_PreflightStates(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)
	req := FlowPreviewRequest{ToStyleID: toStyleID, Cells: cellsOf(t, db, toStyleID), Preflight: true}

	p, err := eng.PreviewFlow(context.Background(), processID, req)
	testutil.MustNoErr(t, err, "no core")
	if p.Preflight.State != FlowPreflightUnchecked || len(p.Preflight.Missing) != 0 {
		t.Errorf("without Core: %+v, want unchecked", p.Preflight)
	}

	coreNeverAnswers(t, eng)
	poster := &fakeFlowPoster{}
	eng.preflightChecker = service.NewPreflightChecker(poster)
	p, err = eng.PreviewFlow(context.Background(), processID, req)
	testutil.MustNoErr(t, err, "core ok")
	if p.Preflight.State != FlowPreflightOK || !reflect.DeepEqual(poster.asked, []string{"PART-NEW"}) {
		t.Errorf("with Core: %+v asked %v, want ok over [PART-NEW]", p.Preflight, poster.asked)
	}

	poster.missing = []string{"PART-NEW"}
	p, err = eng.PreviewFlow(context.Background(), processID, req)
	testutil.MustNoErr(t, err, "core missing")
	if p.Preflight.State != FlowPreflightMissing || !reflect.DeepEqual(p.Preflight.Missing, []string{"PART-NEW"}) ||
		len(p.Preflight.Absent) != 0 {
		t.Errorf("missing stock, all of it spoken for: %+v", p.Preflight)
	}
	poster.absent = []string{"PART-NEW"}
	p, err = eng.PreviewFlow(context.Background(), processID, req)
	testutil.MustNoErr(t, err, "core absent")
	if p.Preflight.State != FlowPreflightMissing || !reflect.DeepEqual(p.Preflight.Absent, []string{"PART-NEW"}) {
		t.Errorf("no bin at all: %+v, want the part in Absent", p.Preflight)
	}

	poster.err = errors.New("core: HTTP 500")
	p, err = eng.PreviewFlow(context.Background(), processID, req)
	testutil.MustNoErr(t, err, "core failing must not fail the preview")
	if p.Preflight.State != FlowPreflightUnchecked {
		t.Errorf("failing Core: %+v, want unchecked", p.Preflight)
	}

	// THE EDIT LOOP DOES NOT ASK. Same engine, same Core, same cells, one
	// field different — and no call is made.
	poster.err, poster.missing, poster.absent, poster.asked = nil, nil, nil, nil
	quiet := FlowPreviewRequest{ToStyleID: toStyleID, Cells: cellsOf(t, db, toStyleID)}
	p, err = eng.PreviewFlow(context.Background(), processID, quiet)
	testutil.MustNoErr(t, err, "preview without preflight")
	if p.Preflight.State != FlowPreflightUnchecked {
		t.Errorf("a preview that did not ask reports %+v, want unchecked", p.Preflight)
	}
	if len(poster.asked) != 0 {
		t.Errorf("a preview that did not ask still called Core with %v — that is one network "+
			"round trip per keystroke on the edit loop", poster.asked)
	}
}

// TestPreviewFlow_SteadyIsTheRequestBuilders: with Steps, a cell's steady
// legs are the request-time builders' output on the claim the draft
// materializes — orders A and B are BuildSwapDispatch's, a sequential line's
// follow-on is BuildSequentialBackfillSteps', Robot 3's is carrierSpec's — for
// every configurable mode, both roles and every index press refill. The table
// names which legs each row owes, so a builder change that drops or adds one
// fails here and not only on the floor. A draft BuildSwapDispatch refuses
// carries its words and no legs. And all of it writes nothing.
func TestPreviewFlow_SteadyIsTheRequestBuilders(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, fromStyleID, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	// Core heard from: before it is, the planner refuses any press-index
	// changeover (refusePressIndexWhenCoreUnavailable) and the preview is that
	// error, with no steady state on it.
	var bins []protocol.PayloadBinTypeInfo
	for _, p := range []string{"PART-OLD", "PART-NEW", "PART-SAME", "PART-GONE", "PART-ADD"} {
		bins = append(bins, protocol.PayloadBinTypeInfo{PayloadCode: p, BinTypeCode: "TOTE"})
	}
	eng.SetPayloadBinTypes(bins)
	stored, err := db.ListStyleNodeClaims(toStyleID)
	testutil.MustNoErr(t, err, "stored claims")
	prior, err := db.GetStyleNodeClaimByNode(toStyleID, "FLOW-SWAP")
	testutil.MustNoErr(t, err, "FLOW-SWAP")
	before := snapshotFlowState(t, db, fromStyleID, toStyleID)

	type leg struct{ leg, position, kind string }
	a, b := leg{SteadyLegA, "", SteadyKindComplex}, leg{SteadyLegB, "", SteadyKindComplex}
	rows := []struct {
		name      string
		mode      protocol.SwapMode
		refill    protocol.RefillBy
		noDest    bool
		noSource  bool
		legs      []leg
		followOns int
		err       string
		// unsent is a swap not complete the builders do not refuse: a field
		// flowspec requires is blank, so a step they make names no node. The
		// preview sends no legs for it, and its error names the field.
		unsent string
	}{
		{name: "sequential", mode: protocol.SwapModeSequential,
			legs: []leg{a, {SteadyLegFollowOn, "FLOW-SWAP", SteadyKindComplex}}, followOns: 1},
		{name: "single_robot", mode: protocol.SwapModeSingleRobot, legs: []leg{a}},
		{name: "two_robot", mode: protocol.SwapModeTwoRobot, legs: []leg{a, b}},
		{name: "press_index/clearing_robot", mode: protocol.SwapModeTwoRobotPressIndex, refill: protocol.RefillByClearingRobot,
			legs: []leg{a, b}},
		{name: "press_index/index_robot", mode: protocol.SwapModeTwoRobotPressIndex, refill: protocol.RefillByIndexRobot,
			legs: []leg{a, b}},
		{name: "press_index/own_robot", mode: protocol.SwapModeTwoRobotPressIndex, refill: protocol.RefillByOwnRobot,
			legs: []leg{a, b, {SteadyLegFollowOn, "FLOW-BACK", SteadyKindRetrieve}}, followOns: 1},
		{name: "two_robot/no_destination", mode: protocol.SwapModeTwoRobot, noDest: true, err: "outbound destination"},
		{name: "sequential/no_destination", mode: protocol.SwapModeSequential, noDest: true, err: "outbound destination"},
		{name: "sequential/no_source", mode: protocol.SwapModeSequential, noSource: true, unsent: "inbound_source"},
		{name: "single_robot/no_destination", mode: protocol.SwapModeSingleRobot, noDest: true, err: "outbound destination"},
		// A blank source flowspec does not require is a swap Core sources
		// (its pickup names no node, and Core picks the bin): drawn as built.
		{name: "two_robot/no_source", mode: protocol.SwapModeTwoRobot, noSource: true, legs: []leg{a, b}},
	}
	for _, row := range rows {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
			name := row.name + "/" + string(role)
			cell := domain.FlowCell{CoreNodeName: "FLOW-SWAP", Role: role, SwapMode: row.mode, PayloadCode: "PART-NEW",
				InboundSource: "FLOW-SRC", InboundStaging: "FLOW-STG", OutboundStaging: "FLOW-OSTG", OutboundDestination: "FLOW-DST"}
			if row.noDest {
				cell.OutboundDestination = ""
			}
			if row.noSource {
				cell.InboundSource = ""
			}
			if row.mode == protocol.SwapModeTwoRobotPressIndex {
				cell.PairedCoreNode = "FLOW-BACK"
				cell.Advanced = domain.AdvancedOf(prior)
				cell.Advanced.RefillBy = row.refill
			}
			cells := cellsOf(t, db, toStyleID)
			at := -1
			for i := range cells {
				if cells[i].CoreNodeName == "FLOW-SWAP" {
					cells[i], at = cell, i
				}
			}
			p, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{ToStyleID: toStyleID, Cells: cells, Steps: true})
			if err != nil {
				var noOrders *FlowNoOrdersError
				if !errors.As(err, &noOrders) {
					t.Fatalf("%s: preview: %v", name, err)
				}
				p = noOrders.Preview
			}
			if len(p.Steady) != len(cells) {
				t.Fatalf("%s: %d steady cells for %d cells, want one each", name, len(p.Steady), len(cells))
			}
			for i := range cells {
				if p.Steady[i].CoreNodeName != cells[i].CoreNodeName {
					t.Errorf("%s: steady[%d] is %s, want the request's order (%s)", name, i, p.Steady[i].CoreNodeName, cells[i].CoreNodeName)
				}
			}
			got := p.Steady[at]

			// The claim the request-time builders would be handed: the draft's.
			claim := draftFlow(toStyleID, stored, cells, domain.ClaimSourceHMI, "", nil, nil).cells[at].claim
			if got.Role != string(claim.Role) || got.SwapMode != string(row.mode) {
				t.Errorf("%s: role %q mode %q, want %q %q", name, got.Role, got.SwapMode, claim.Role, row.mode)
			}
			d, derr := BuildSwapDispatch(&processes.Node{Name: claim.CoreNodeName}, &claim)
			if row.err != "" {
				if derr == nil || got.Error != derr.Error() || !strings.Contains(got.Error, row.err) || got.Legs == nil || len(got.Legs) != 0 {
					t.Errorf("%s: error %q legs %+v, want BuildSwapDispatch's refusal (%v) and no legs", name, got.Error, got.Legs, derr)
				}
				raw, err := json.Marshal(got)
				testutil.MustNoErr(t, err, "marshal the refused cell")
				if !strings.Contains(string(raw), `"legs":[]`) {
					t.Errorf("%s: %s, want legs as [] not null", name, raw)
				}
				continue
			}
			if derr != nil || d == nil {
				t.Fatalf("%s: BuildSwapDispatch refused the row's own draft: %v", name, derr)
			}
			if row.unsent != "" {
				// The builders take it, and a step they make names no node:
				// what the preview does not draw.
				built := append(append([]protocol.ComplexOrderStep{}, d.steps(0)...), d.steps(1)...)
				if row.mode == protocol.SwapModeSequential {
					built = append(built, BuildSequentialBackfillSteps(&claim)...)
				}
				nodeless := false
				for _, s := range built {
					nodeless = nodeless || (s.Node == "" && (s.Action == protocol.ActionPickup || s.Action == protocol.ActionDropoff))
				}
				if !nodeless {
					t.Errorf("%s: the builders' steps all name a node; the row pins nothing", name)
				}
				if !strings.Contains(got.Error, row.unsent) || got.Legs == nil || len(got.Legs) != 0 || got.FollowOns != 0 {
					t.Errorf("%s: error %q legs %+v follow_ons %d, want the swap not complete (%s) and no legs", name, got.Error, got.Legs, got.FollowOns, row.unsent)
				}
				continue
			}
			var want []SteadyLeg
			for _, l := range row.legs {
				w := SteadyLeg{Leg: l.leg, Position: l.position, Kind: l.kind}
				switch {
				case l.leg == SteadyLegA:
					w.Steps = d.steps(0)
				case l.leg == SteadyLegB:
					w.Steps = d.steps(1)
				case l.kind == SteadyKindComplex:
					w.Steps = BuildSequentialBackfillSteps(&claim)
				default:
					s := carrierSpec(&claim, l.position, 1)
					w.Retrieve = &SteadyRetrieve{Source: s.Source, Delivery: s.Delivery, PayloadCode: s.Payload, Empty: s.Empty}
					// The spec's fields, said outright, so the row does not only
					// agree with itself.
					if *w.Retrieve != (SteadyRetrieve{Source: "FLOW-SRC", Delivery: l.position, PayloadCode: "PART-NEW",
						Empty: role == protocol.ClaimRoleProduce}) {
						t.Errorf("%s: Robot 3's carrier is %+v", name, *w.Retrieve)
					}
				}
				want = append(want, w)
			}
			if !reflect.DeepEqual(got.Legs, want) {
				gj, gerr := json.Marshal(got.Legs)
				testutil.MustNoErr(t, gerr, "marshal the preview's legs")
				wj, werr := json.Marshal(want)
				testutil.MustNoErr(t, werr, "marshal the builders' legs")
				t.Errorf("%s: legs\n got  %s\n want %s", name, gj, wj)
			}
			if got.FollowOns != d.FollowOns || got.FollowOns != row.followOns || got.Error != "" {
				t.Errorf("%s: follow_ons %d (dispatch %d, row %d), error %q", name, got.FollowOns, d.FollowOns, row.followOns, got.Error)
			}
			// THE WIRE KEYS the page is built against, said once, on the row that
			// carries every one of them.
			if row.name == "press_index/own_robot" {
				raw, err := json.Marshal(got)
				testutil.MustNoErr(t, err, "marshal the own_robot cell")
				for _, key := range []string{`"core_node_name":"FLOW-SWAP"`, `"role":"` + string(role) + `"`,
					`"swap_mode":"two_robot_press_index"`, `"follow_ons":1`, `"leg":"A","kind":"complex","steps":[`,
					`"leg":"follow_on","position":"FLOW-BACK","kind":"retrieve","retrieve":{"source":"FLOW-SRC","delivery":"FLOW-BACK","payload_code":"PART-NEW","empty":`} {
					if !strings.Contains(string(raw), key) {
						t.Errorf("%s: %s does not carry %s", name, raw, key)
					}
				}
			}
		}
	}
	if after := snapshotFlowState(t, db, fromStyleID, toStyleID); !reflect.DeepEqual(after, before) {
		t.Errorf("a preview with its steady state changed stored state:\n before %+v\n after  %+v", before, after)
	}
}

// TestPreviewFlow_SteadyRidesTheRunningStyleAndTheNoOrdersRefusal: the steady
// state is the draft's and not the plan's, so the running style's preview
// (which plans nothing) carries it, and so does a preview that fires nothing,
// on the refusal the handler writes as its 400. A mode with no complex swap
// (the retired simple) is a cell with no legs and no error.
func TestPreviewFlow_SteadyRidesTheRunningStyleAndTheNoOrdersRefusal(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, fromStyleID, _ := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	running, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{
		ToStyleID: fromStyleID, Cells: cellsOf(t, db, fromStyleID), Steps: true,
	})
	testutil.MustNoErr(t, err, "running style")
	if !running.Running || len(running.Steady) != 3 {
		t.Fatalf("running %v, %d steady cells, want the running style's three", running.Running, len(running.Steady))
	}
	for _, c := range running.Steady {
		if len(c.Legs) != 2 || c.Error != "" {
			t.Errorf("running style: %s has %d legs (%q), want its two_robot pair", c.CoreNodeName, len(c.Legs), c.Error)
		}
	}

	db2 := testEngineDB(t)
	processID2, _, _, toStyleID2 := seedNoChangeScenario(t, db2)
	_, err = testEngine(t, db2).PreviewFlow(context.Background(), processID2, FlowPreviewRequest{
		ToStyleID: toStyleID2, Cells: cellsOf(t, db2, toStyleID2), Steps: true,
	})
	var noOrders *FlowNoOrdersError
	if !errors.As(err, &noOrders) {
		t.Fatalf("err = %v, want *FlowNoOrdersError", err)
	}
	// NC-NODE's row is "simple", a type with no swap of its own: its steady
	// cell carries REQUEST's refusal by name (brief M answer 3), where it read
	// as a bare move with no legs and no error.
	if s := noOrders.Preview.Steady; len(s) != 1 || s[0].CoreNodeName != "NC-NODE" ||
		!strings.Contains(s[0].Error, `the swap type "simple" has no swap of its own`) || len(s[0].Legs) != 0 {
		t.Errorf("the refusal's steady state = %+v, want NC-NODE with no legs and the refusal by name", s)
	}
}

// TestPreviewFlow_TheReadinessCheckAsksThePlanner: the save preview's pair
// check reports what the planner answers for the running style into the
// draft, and nothing else. A staged 1-Robot Swap into a one-node Sequential
// A/B with no staging plans (rule 6 borrows the leaving style's staging), so
// it has no finding; a 2-Robot Swap with No staging into an Index Swap with no
// staging and no source cannot be planned, so it has one, naming the position,
// the entering style and its inbound source, marked FindingStartCheck: START
// refuses on it and SaveFlow does not, so the desktop's Save does not wait on
// it (cold-start.js pinStylesSaveWaitsOnTheSave).
func TestPreviewFlow_TheReadinessCheckAsksThePlanner(t *testing.T) {
	t.Parallel()
	consume := protocol.ClaimRoleConsume
	cases := []struct {
		name         string
		leave, enter []domain.NodeClaim
		want         string // "" for no finding, else node/side/field
	}{
		{"plans", rulesClaimsOn(1, rulesVariant{protocol.SwapModeSingleRobot, 1}, consume, "LINE", "PART-L", true),
			rulesClaimsOn(2, rulesVariant{protocol.SwapModeSequential, 1}, consume, "LINE", "PART-E", false), ""},
		{"cannot plan", rulesClaimsOn(1, rulesVariant{protocol.SwapModeTwoRobot, 1}, consume, "LINE", "PART-L", false),
			func() []domain.NodeClaim {
				c := rulesClaimsOn(2, rulesVariant{protocol.SwapModeTwoRobotPressIndex, 2}, consume, "LINE", "PART-E", false)
				c[0].InboundSource = ""
				return c
			}(), "LINE/to/inbound_source/start"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := testEngine(t, testEngineDB(t))
			rulesTableSeed(t, eng, tc.leave, tc.enter, [][2]string{{"PART-L", "TOTE"}, {"PART-E", "TOTE"}})
			p, err := eng.PreviewFlow(context.Background(), 1, FlowPreviewRequest{ToStyleID: 2, Cells: cellsOf(t, eng.db, 2)})
			var noOrders *FlowNoOrdersError
			if errors.As(err, &noOrders) {
				p, err = noOrders.Preview, nil
			}
			testutil.MustNoErr(t, err, "preview")
			var got []string
			for _, f := range p.Findings {
				if f.Severity == domain.SeverityError && f.CoreNodeName == "LINE" && (f.Side == flowspec.SideFrom || f.Side == flowspec.SideTo) &&
					f.Field != flowspec.PayloadCode {
					got = append(got, f.CoreNodeName+"/"+string(f.Side)+"/"+string(f.Field)+"/"+f.Check)
				}
			}
			switch {
			case tc.want == "" && len(got) > 0:
				t.Errorf("the pair plans, but the preview reports %v", got)
			case tc.want != "" && (len(got) != 1 || got[0] != tc.want):
				t.Errorf("the preview reports %v, want one finding %s", got, tc.want)
			}
		})
	}
}

// TestPreviewFlow_FindingsFromValidatorAndReadiness: a cell the validator
// refuses is a to-side finding on its field; a pair the planner would refuse
// is a readiness finding; both in the one sorted list, and only errors.
func TestPreviewFlow_FindingsFromValidatorAndReadiness(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, fromStyleID, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	// A legacy from row with no destination: the store refuses writing one
	// today, so it is blanked the way an old row would hold it.
	from, err := db.GetStyleNodeClaimByNode(fromStyleID, "FLOW-SWAP")
	testutil.MustNoErr(t, err, "from claim")
	_, err = db.Exec(`UPDATE style_node_claims SET outbound_destination='' WHERE id=?`, from.ID)
	testutil.MustNoErr(t, err, "blank destination")
	cells := cellsOf(t, db, toStyleID)
	for i := range cells {
		if cells[i].CoreNodeName == "FLOW-SWAP" {
			cells[i].PayloadCode = ""
		}
	}

	p, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{ToStyleID: toStyleID, Cells: cells})
	if err != nil {
		var noOrders *FlowNoOrdersError
		if !errors.As(err, &noOrders) {
			t.Fatalf("preview: %v", err)
		}
		p = noOrders.Preview
	}
	got := map[string]bool{}
	for _, f := range p.Findings {
		if f.Severity != domain.SeverityError {
			t.Errorf("a non-error finding reached the preview: %+v", f)
		}
		got[f.CoreNodeName+"/"+string(f.Side)+"/"+string(f.Field)] = true
	}
	if !got["FLOW-SWAP/to/payload_code"] {
		t.Errorf("no to-side payload_code finding for a cell with no part: %+v", p.Findings)
	}
	if !got["FLOW-SWAP/from/outbound_destination"] {
		t.Errorf("no from-side outbound_destination readiness finding: %+v", p.Findings)
	}
	// THE THIRD IS OWNER RULING R8'S, and this draft earns it: blanking
	// FLOW-SWAP's payload leaves PART-NEW — a part the stored flow names —
	// on no position at all. It carries NO node, which is the whole point:
	// "which position?" is what it is asking.
	if !got["/to/payload_code"] {
		t.Errorf("no unplaced-part finding for a draft that dropped PART-NEW's only position: %+v", p.Findings)
	}
	for _, f := range p.Findings {
		if f.CoreNodeName == "" && f.Message != "1 part needs a position: PART-NEW" {
			t.Errorf("the unplaced-part finding does not name the part: %q", f.Message)
		}
	}
	if len(got) != 3 {
		t.Errorf("findings = %+v, want exactly the three", p.Findings)
	}
}

// TestSaveFlow_RunningStyleSavesAndStartsNothing is owner ruling R3's first
// half: a save to the style on the press writes its rows and starts nothing —
// no changeover row, no orders, post_cutover untouched — and its fingerprint
// is the one the same rows give when it is not the running style.
func TestSaveFlow_RunningStyleSavesAndStartsNothing(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, fromStyleID, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)

	cells := cellsOf(t, db, fromStyleID)
	for i := range cells {
		cells[i].InboundSource = "FLOW-SRC-2" // a source change: the flexible half of R3
	}
	// THE PREVIEW'S FINGERPRINT IS THE SAVE'S. A preview of the running style
	// plans nothing, so this is the one thing it still has to get right: the
	// save is judged against it, and a preview that handed back a fingerprint
	// the save recomputes differently would 409 every time.
	//
	// (It is NOT a hash of the target's rows alone — FlowFingerprint spans the
	// active style, its claims, the target and the routing set, because a
	// preview is a plan over both sides. For the running style both sides are
	// the same rows, which is why this comes out stable; see the report.)
	preview, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{
		ToStyleID: fromStyleID, Cells: cells,
	})
	testutil.MustNoErr(t, err, "preview the running style")
	fp := preview.Fingerprint

	before := snapshotFlowState(t, db, toStyleID)
	res, err := eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceHMI, ToStyleID: fromStyleID, Cells: cells,
		Fingerprint: fp, CalledBy: "Press 400",
	})
	testutil.MustNoErr(t, err, "save to the running style")
	if res.Written != len(cells) {
		t.Errorf("wrote %d of %d cells", res.Written, len(cells))
	}
	saved, err := db.ListStyleNodeClaims(fromStyleID)
	testutil.MustNoErr(t, err, "reload")
	for _, c := range saved {
		if c.InboundSource != "FLOW-SRC-2" {
			t.Errorf("%s kept %q: a mid-run source change is what the next trip reads", c.CoreNodeName, c.InboundSource)
		}
	}
	// Nothing started. A changeover row, an order, or a touched node count
	// would all be this save doing something to the press.
	if _, err := db.GetActiveProcessChangeover(processID); err == nil {
		t.Error("the save started a changeover; R3 says it writes rows and starts nothing")
	}
	if after := snapshotFlowState(t, db, toStyleID); after.orderRows != before.orderRows || after.nodeRows != before.nodeRows {
		t.Errorf("the save moved something outside the style's own rows:\n before %+v\n after  %+v", before, after)
	}
}

// TestSaveFlow_RunningStyleRefusesAPositionMove is owner ruling R3's other
// half, and the reason it has one. Sources, destinations and routes save
// freely mid-run; MOVING the running style off a position while its bin is on
// it is refused by name, because every runtime reader keys on the node name —
// see refuseRunningPositionMove for the list and what each one does. A move
// that leaves no bin behind saves (flow_running_move_test.go).
func TestSaveFlow_RunningStyleRefusesAPositionMove(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, fromStyleID, _ := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)
	holdActableBins(t, eng, binRow("FLOW-GONE", "BIN-7", "PART-GONE"), bareRow("FLOW-ADD"))
	before := snapshotFlowState(t, db, fromStyleID)
	fp, err := eng.FlowFingerprint(processID, fromStyleID)
	testutil.MustNoErr(t, err, "fingerprint")

	moved := cellsOf(t, db, fromStyleID)
	for i := range moved {
		if moved[i].CoreNodeName == "FLOW-GONE" {
			moved[i].CoreNodeName = "FLOW-ADD" // the same part, a different position
		}
	}
	_, err = eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceHMI, ToStyleID: fromStyleID, Cells: moved,
		Fingerprint: fp, CalledBy: "Press 400",
	})
	if !errors.Is(err, ErrRunningPositionMove) {
		t.Fatalf("moving a running position: err = %v, want ErrRunningPositionMove", err)
	}
	// BY NAME, both ends: which position is being left and which is being
	// taken, so the screen can say which is which.
	for _, want := range []string{"FLOW-GONE", "BIN-7", "FLOW-ADD"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %s: %v", want, err)
		}
	}
	if after := snapshotFlowState(t, db, fromStyleID); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused save wrote something:\n before %+v\n after  %+v", before, after)
	}
}

// TestSaveFlow_APartLeftWithNoPositionIsAFindingAndStillSaves is owner ruling
// R8 (2026-09-12), both halves at once.
//
// An apply that leaves parts unplaced SAVES — the engineer is part way through
// moving a part onto a new shape, and a half-built flow is not a reason to lose
// the work. What it may not do is go unsaid: the preview reports it as an error
// finding naming the parts, which is what takes the START away on both
// surfaces.
func TestSaveFlow_APartLeftWithNoPositionIsAFindingAndStillSaves(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)

	// Keep one of the target's three cells and drop the other two: the shape
	// an apply writes when the preset names fewer positions than the style
	// was running. PART-SAME carries across on FLOW-SAME; PART-NEW and
	// PART-ADD are left with nowhere to sit.
	var kept []domain.FlowCell
	for _, c := range cellsOf(t, db, toStyleID) {
		if c.CoreNodeName == "FLOW-SAME" {
			kept = append(kept, c)
		}
	}
	if len(kept) != 1 {
		t.Fatalf("the fixture no longer has FLOW-SAME to keep: %d cells", len(kept))
	}

	preview, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{
		ToStyleID: toStyleID, Cells: kept,
	})
	if err != nil {
		var noOrders *FlowNoOrdersError
		if !errors.As(err, &noOrders) {
			t.Fatalf("preview: %v", err)
		}
		preview = noOrders.Preview
	}
	var loose *domain.NodeFinding
	for i := range preview.Findings {
		if preview.Findings[i].CoreNodeName == "" {
			loose = &preview.Findings[i]
		}
	}
	if loose == nil {
		t.Fatalf("no unplaced-part finding for a draft that dropped two parts' only positions: %+v", preview.Findings)
	}
	// BY NAME, AND WITH NO NODE. "Which position?" is the question it exists
	// to ask, so naming one would be answering it.
	for _, want := range []string{"2 parts need a position", "PART-ADD", "PART-NEW"} {
		if !strings.Contains(loose.Message, want) {
			t.Errorf("the finding does not name %s: %q", want, loose.Message)
		}
	}
	if loose.Severity != domain.SeverityError {
		t.Errorf("severity = %q; an unplaced part takes START away, so it is an error", loose.Severity)
	}

	// AND IT SAVES. The rows the request named are written and the rest are
	// dropped; the finding took nothing away from the save.
	res, err := eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceAdmin, CalledBy: "apply", ToStyleID: toStyleID,
		Cells: kept, Fingerprint: preview.Fingerprint,
	})
	if err != nil {
		t.Fatalf("a save that unplaces parts was refused: %v", err)
	}
	if res.Written != 1 || res.Deleted != 2 {
		t.Errorf("wrote %d / deleted %d, want 1 / 2", res.Written, res.Deleted)
	}
	after, err := db.ListStyleNodeClaims(toStyleID)
	testutil.MustNoErr(t, err, "reload")
	if len(after) != 1 || after[0].CoreNodeName != "FLOW-SAME" {
		t.Errorf("after the save the style runs %+v, want FLOW-SAME alone", after)
	}
	// AND THE FINDING IS GONE, because a style's parts ARE its claims: the
	// parts that lost their positions left the style with them. That is why
	// this is a DRAFT-time finding and there is nothing for a start to
	// re-check — see the report's R8 answer.
	next, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{
		ToStyleID: toStyleID, Cells: kept,
	})
	if err != nil {
		var noOrders *FlowNoOrdersError
		if !errors.As(err, &noOrders) {
			t.Fatalf("second preview: %v", err)
		}
		next = noOrders.Preview
	}
	for _, f := range next.Findings {
		if f.CoreNodeName == "" {
			t.Errorf("the saved flow still reports a part with no position: %q", f.Message)
		}
	}
}

// TestPreviewFlow_ANoPartnerPositionIsAWarningAndSaves: a Sequential A/B cell
// with no partner is a one-node line (final brief 2b), and the save warns in
// one line (point 3). The preview carries the validator's warning on the
// cell's partner field, to side, the only finding of the draft; the save,
// which refuses on errors only, takes the flow. A cell given its partner
// previews with no warning.
func TestPreviewFlow_ANoPartnerPositionIsAWarningAndSaves(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)
	cells := cellsOf(t, db, toStyleID)
	for i := range cells {
		if cells[i].CoreNodeName == "FLOW-SWAP" {
			cells[i].SwapMode = protocol.SwapModeSequential
		}
	}
	preview := func(cells []domain.FlowCell) *FlowPreview {
		t.Helper()
		p, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{ToStyleID: toStyleID, Cells: cells})
		if err != nil {
			var noOrders *FlowNoOrdersError
			if !errors.As(err, &noOrders) {
				t.Fatalf("preview: %v", err)
			}
			p = noOrders.Preview
		}
		return p
	}
	p := preview(cells)
	want := domain.NodeFinding{CoreNodeName: "FLOW-SWAP", Side: flowspec.SideTo, Field: flowspec.PairedCoreNode,
		Severity: domain.SeverityWarning,
		Message:  "FLOW-SWAP has no partner: one node, empty from each lift until the next bin is set down"}
	if len(p.Findings) != 1 || p.Findings[0] != want {
		t.Errorf("findings %+v, want only %+v", p.Findings, want)
	}
	if _, err := eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceAdmin, CalledBy: "one-node", ToStyleID: toStyleID,
		Cells: cells, Fingerprint: p.Fingerprint,
	}); err != nil {
		t.Fatalf("a flow with a one-node line was refused: %v", err)
	}
	saved, err := db.GetStyleNodeClaimByNode(toStyleID, "FLOW-SWAP")
	testutil.MustNoErr(t, err, "the saved claim")
	if saved.SwapMode != protocol.SwapModeSequential || saved.PairedCoreNode != "" {
		t.Errorf("saved %s with partner %q, want sequential with none", saved.SwapMode, saved.PairedCoreNode)
	}
	for i := range cells {
		if cells[i].CoreNodeName == "FLOW-SWAP" {
			cells[i].PairedCoreNode = "FLOW-GONE"
		}
	}
	if p := preview(cells); len(p.Findings) != 0 {
		t.Errorf("a cell with its partner previews findings %+v, want none", p.Findings)
	}
}

// TestPreviewFlow_TheSetupCheck (brief J, J4): a setup whose old cart is set
// down on the home that still holds the next cart, with nothing lifted there
// first and no other spot on that loader, previews one warning on the cell's
// outbound destination; every other setup previews none. Each row is FLOW-SWAP
// drafted through LDR-HOME, the home of its part on the dedicated loader LDR,
// which also holds LDR-HOME-B, the home of another part, and the row's spots.
// The preview asks for the steady state, as the desktop's previews do. The
// warning carries check "setup_check", the word the composer draws in the
// bar's warning style (brief J decision 5; cold-start.js pinFirstStyleNote).
func TestPreviewFlow_TheSetupCheck(t *testing.T) {
	t.Parallel()
	const home = "LDR-HOME"
	note := domain.NodeFinding{CoreNodeName: "FLOW-SWAP", Side: flowspec.SideTo, Field: flowspec.OutboundDestination,
		Severity: domain.SeverityWarning, Check: "setup_check",
		Message: "FLOW-SWAP's old bin goes back to LDR-HOME, which still holds the " +
			"next bin, and that loader has no buffer and no second home for PART-NEW. Each swap waits until someone " +
			"frees a spot"}
	route := func(mode protocol.SwapMode, source, staging, dest string) func(c *domain.FlowCell) {
		return func(c *domain.FlowCell) {
			c.SwapMode, c.InboundSource, c.InboundStaging, c.OutboundDestination = mode, source, staging, dest
		}
	}
	seq := route(protocol.SwapModeSequential, home, "", home)
	paired := func(c *domain.FlowCell) { seq(c); c.PairedCoreNode = "FLOW-GONE" }
	index := func(refill protocol.RefillBy) func(c *domain.FlowCell) {
		return func(c *domain.FlowCell) {
			route(protocol.SwapModeTwoRobotPressIndex, home, "", home)(c)
			c.PairedCoreNode = "FLOW-BACK"
			c.Advanced.RefillBy = refill
		}
	}
	single := func(c *domain.FlowCell) {
		route(protocol.SwapModeSingleRobot, home, "FLOW-STG", home)(c)
		c.OutboundStaging = "FLOW-OSTG"
	}
	buffer := protocol.LoaderPosition{CoreNodeName: "LDR-BUF", HomeKind: protocol.LoaderHomeKindBuffer}
	home2 := protocol.LoaderPosition{CoreNodeName: "LDR-HOME2", PayloadCode: "PART-NEW", HomeKind: protocol.LoaderHomeKindHome}
	// What a Core that predates home_kind sends for a buffer.
	unkinded := protocol.LoaderPosition{CoreNodeName: "LDR-SPARE"}
	rows := []struct {
		name  string
		cell  func(c *domain.FlowCell)
		spots []protocol.LoaderPosition
		// noFacts: the Edge has not heard Core's node list.
		noFacts bool
		note    bool
	}{
		{name: "the plant's line: 2-Robot Swap, its home its source, staging and destination",
			cell: route(protocol.SwapModeTwoRobot, home, home, home)},
		{name: "the plant's line saved with No staging: its home its source and destination, staging blank",
			cell: route(protocol.SwapModeTwoRobot, home, "", home)},
		{name: "Sequential A/B, one node, through one home, no spare", cell: seq, note: true},
		{name: "Sequential A/B, paired, through one home, no spare", cell: paired, note: true},
		{name: "Sequential A/B, one node, through one home and a buffer", cell: seq, spots: []protocol.LoaderPosition{buffer}},
		{name: "Sequential A/B, one node, through one home and a second home of the part", cell: seq,
			spots: []protocol.LoaderPosition{home2}},
		{name: "Sequential A/B, one node, through one home and a position with no kind and no part", cell: seq,
			spots: []protocol.LoaderPosition{unkinded}},
		{name: "Sequential A/B, one node, through one home, the Edge holding no loader facts", cell: seq, noFacts: true},
		{name: "Sequential A/B, a market feeds the line and the old cart goes to the home, no spare",
			cell: route(protocol.SwapModeSequential, "FLOW-SRC", "", home)},
		{name: "1-Robot Swap through one home, its staging off the loader", cell: single},
		{name: "Index Swap, one home its source and destination, no spare", cell: index(protocol.RefillByClearingRobot),
			note: true},
		{name: "Index Swap, the same, Robot 2 brings the next cart", cell: index(protocol.RefillByIndexRobot)},
		{name: "Index Swap, the same, Robot 3 brings the next cart", cell: index(protocol.RefillByOwnRobot), note: true},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, _, toStyleID := seedFlowScenario(t, db)
			eng := testEngine(t, db)
			// Core heard from, as TestPreviewFlow_SteadyIsTheRequestBuilders: the
			// planner refuses a press-index changeover until it has.
			var bins []protocol.PayloadBinTypeInfo
			for _, p := range []string{"PART-OLD", "PART-NEW", "PART-SAME", "PART-GONE", "PART-ADD"} {
				bins = append(bins, protocol.PayloadBinTypeInfo{PayloadCode: p, BinTypeCode: "TOTE"})
			}
			eng.SetPayloadBinTypes(bins)
			if !row.noFacts {
				testutil.MustNoErr(t, eng.SetCoreLoaders([]protocol.LoaderInfo{{Name: "LDR", LoaderKey: "loader:1",
					Role: string(protocol.ClaimRoleProduce), Layout: protocol.LoaderLayoutDedicatedPositions,
					Replenishment: protocol.LoaderReplenishmentOperator,
					Positions: append([]protocol.LoaderPosition{
						{CoreNodeName: home, PayloadCode: "PART-NEW", HomeKind: protocol.LoaderHomeKindHome},
						{CoreNodeName: "LDR-HOME-B", PayloadCode: "PART-Y", HomeKind: protocol.LoaderHomeKindHome},
					}, row.spots...)}}), "the loader")
			}
			prior, err := db.GetStyleNodeClaimByNode(toStyleID, "FLOW-SWAP")
			testutil.MustNoErr(t, err, "FLOW-SWAP")
			cells := cellsOf(t, db, toStyleID)
			at := -1
			for i := range cells {
				if cells[i].CoreNodeName == "FLOW-SWAP" {
					cells[i].Advanced = domain.AdvancedOf(prior)
					row.cell(&cells[i])
					at = i
				}
			}
			p, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{ToStyleID: toStyleID,
				Cells: cells, Steps: true})
			if err != nil {
				var noOrders *FlowNoOrdersError
				if !errors.As(err, &noOrders) {
					t.Fatalf("preview: %v", err)
				}
				p = noOrders.Preview
			}
			// The row checks a cell the builders made legs for, or it checks nothing.
			if s := p.Steady[at]; s.Error != "" || len(s.Legs) == 0 {
				t.Fatalf("FLOW-SWAP's steady state is %q with %d legs: the row asks the check nothing", s.Error, len(s.Legs))
			}
			// Everything the preview says of FLOW-SWAP but the no-partner warning,
			// which is the validator's.
			var got []domain.NodeFinding
			for _, f := range p.Findings {
				if f.CoreNodeName == "FLOW-SWAP" && f.Field != flowspec.PairedCoreNode {
					got = append(got, f)
				}
			}
			var want []domain.NodeFinding
			if row.note {
				want = []domain.NodeFinding{note}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("FLOW-SWAP previews\n\t%+v\nwant\n\t%+v", got, want)
			}
		})
	}
}

func enableComposer(t *testing.T, db *store.DB, processID int64) {
	t.Helper()
	testutil.MustNoErr(t, db.SetFlowComposerEnabled(processID, true), "enable composer")
}

// TestSaveFlow_RefusalsHaveNoSideEffects: gate off, stale fingerprint and an
// invalid cell are each refused with nothing written — no row, no updated_at,
// no outbox row.
//
// THE RUNNING STYLE IS NOT ONE OF THEM ANY MORE (owner ruling R3,
// 2026-09-12); see TestSaveFlow_RunningStyleSavesAndStartsNothing and
// TestSaveFlow_RunningStyleRefusesAPositionMove.
func TestSaveFlow_RefusalsHaveNoSideEffects(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, fromStyleID, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	cells := cellsOf(t, db, toStyleID)
	cells[0].PayloadCode = "PART-NEWER"
	before := snapshotFlowState(t, db, fromStyleID, toStyleID)
	fp, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "fingerprint")

	_, err = eng.SaveFlow(processID, FlowSaveRequest{Source: domain.ClaimSourceHMI, ToStyleID: toStyleID, Cells: cells, Fingerprint: fp, CalledBy: "Press 400"})
	if !errors.Is(err, ErrFlowComposerDisabled) {
		t.Errorf("gate off: err = %v, want ErrFlowComposerDisabled", err)
	}
	enableComposer(t, db, processID)

	_, err = eng.SaveFlow(processID, FlowSaveRequest{Source: domain.ClaimSourceHMI, ToStyleID: toStyleID, Cells: cells, Fingerprint: "stale", CalledBy: "Press 400"})
	if !errors.Is(err, ErrFlowStale) {
		t.Errorf("stale: err = %v, want ErrFlowStale", err)
	}

	bad := append([]domain.FlowCell(nil), cells...)
	bad = append(bad, domain.FlowCell{CoreNodeName: "CO-NEW", Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "",
		InboundStaging: "FLOW-STG", InboundSource: "FLOW-SRC", OutboundDestination: "FLOW-DST"})
	_, err = eng.SaveFlow(processID, FlowSaveRequest{Source: domain.ClaimSourceHMI, ToStyleID: toStyleID, Cells: bad, Fingerprint: fp, CalledBy: "Press 400"})
	var invalid *FlowValidationError
	if !errors.As(err, &invalid) || len(invalid.Findings) == 0 || invalid.Findings[0].CoreNodeName != "CO-NEW" {
		t.Errorf("invalid cell: err = %v, want *FlowValidationError naming CO-NEW", err)
	}

	if after := snapshotFlowState(t, db, fromStyleID, toStyleID); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused save changed stored state:\n before %+v\n after  %+v", before, after)
	}
	again, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "eng.FlowFingerprint")
	if again != fp {
		t.Error("the fingerprint moved under refused saves")
	}
}

// TestSaveFlow_WritesTheFlowStampedHMI: cells are written through UpsertClaim
// with source hmi and the station's name, a replace-all deletes what the
// request left out, a cell carrying a setting the composer does not show is
// written like any other and keeps that setting, and the returned fingerprint
// is the one a start must now carry.
// TestSaveFlow_RefusesASaveThatDoesNotSayWhoMadeIt: the guard in front of the
// whole call, and the reason it is a refusal.
//
// MaterializeClaim reads an EMPTY source as domain.ClaimSourceAdmin, so a
// caller who forgot would write "a person on the desktop did this" onto every
// claim it touched — silently, and wrongly, which is the failure mode R1
// exists to end. Refused before the gate, the seam and the fingerprint, so a
// caller finds out on the first call rather than on a process that happens to
// have the composer enabled.
func TestSaveFlow_RefusesASaveThatDoesNotSayWhoMadeIt(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	for _, src := range []string{"", "operator_station", "generated"} {
		_, err := eng.SaveFlow(1, FlowSaveRequest{ToStyleID: 1, Source: src})
		if !errors.Is(err, ErrFlowSourceUnset) {
			t.Errorf("SaveFlow with source %q: err = %v, want ErrFlowSourceUnset", src, err)
		}
	}
}

func TestSaveFlow_WritesTheFlowStampedHMI(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)
	// FLOW-SAME's claim gets a reorder point so it collapses locked. It used
	// to be given a capacity, which no longer locks anything: capacity is
	// resolved from the payload catalog, not authored on the claim.
	same, err := db.GetStyleNodeClaimByNode(toStyleID, "FLOW-SAME")
	testutil.MustNoErr(t, err, "get claim")
	in := domain.InputFromClaim(*same)
	in.ReorderPoint = 500
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	testutil.MustNoErr(t, err, "lock claim")

	fp, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "fingerprint")
	var cells []domain.FlowCell
	for _, c := range cellsOf(t, db, toStyleID) {
		switch c.CoreNodeName {
		case "FLOW-SWAP":
			c.PayloadCode = "PART-NEWER"
			cells = append(cells, c)
		case "FLOW-SAME":
			// Carries a reorder point the composer does not show. It is
			// written like any other cell now; the reorder point survives,
			// which the assertion after the save says.
			cells = append(cells, c)
		}
		// FLOW-ADD is left out: under replace-all it is deleted.
	}
	cells = append(cells, domain.FlowCell{CoreNodeName: "FLOW-FRESH", Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
		PayloadCode: "PART-FRESH", InboundStaging: "FLOW-STG", InboundSource: "FLOW-SRC", OutboundDestination: "FLOW-DST"})

	res, err := eng.SaveFlow(processID, FlowSaveRequest{Source: domain.ClaimSourceHMI, ToStyleID: toStyleID, Cells: cells, Fingerprint: fp, CalledBy: "Press 400"})
	testutil.MustNoErr(t, err, "save")
	if res.Written != 3 || res.Deleted != 1 {
		t.Errorf("written %d deleted %d, want 3 written (swap + same + fresh) and 1 deleted (FLOW-ADD)", res.Written, res.Deleted)
	}
	after, err := db.ListStyleNodeClaims(toStyleID)
	testutil.MustNoErr(t, err, "list after")
	byNode := map[string]processes.NodeClaim{}
	for _, c := range after {
		byNode[c.CoreNodeName] = c
	}
	if _, gone := byNode["FLOW-ADD"]; gone {
		t.Error("FLOW-ADD's claim survived a replace-all that left it out")
	}
	if c := byNode["FLOW-SWAP"]; c.PayloadCode != "PART-NEWER" || c.Source != domain.ClaimSourceHMI || c.CalledBy != "Press 400" {
		t.Errorf("FLOW-SWAP = %+v, want PART-NEWER stamped hmi / Press 400", c)
	}
	if c := byNode["FLOW-FRESH"]; c.PayloadCode != "PART-FRESH" || c.Source != domain.ClaimSourceHMI {
		t.Errorf("FLOW-FRESH = %+v, want a new hmi claim", c)
	}
	// Written by the operator — and its reorder point, which the composer
	// never showed, came through the write untouched.
	if c := byNode["FLOW-SAME"]; c.Source != domain.ClaimSourceHMI || c.ReorderPoint != 500 {
		t.Errorf("FLOW-SAME = %+v, want written by hmi with reorder point 500 intact", c)
	}
	now, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "fingerprint after")
	if res.Fingerprint != now || res.Fingerprint == fp {
		t.Errorf("returned fingerprint %q, recomputed %q, before %q — the save must return the NEW one", res.Fingerprint, now, fp)
	}
	// A second save with the old fingerprint is stale; with the new one it lands.
	if _, err := eng.SaveFlow(processID, FlowSaveRequest{Source: domain.ClaimSourceHMI, ToStyleID: toStyleID, Cells: cells, Fingerprint: fp, CalledBy: "Press 400"}); !errors.Is(err, ErrFlowStale) {
		t.Errorf("old fingerprint after a save: err = %v, want ErrFlowStale", err)
	}
	if _, err := eng.SaveFlow(processID, FlowSaveRequest{Source: domain.ClaimSourceHMI, ToStyleID: toStyleID, Cells: cells, Fingerprint: res.Fingerprint, CalledBy: "Press 400"}); err != nil {
		t.Errorf("new fingerprint: %v", err)
	}
}

// TestFlowFingerprint_TracksTheStoredRows: the engine's fingerprint moves
// with a claim edit on either side and a routing flip, and not with an
// attribution-only rewrite.
func TestFlowFingerprint_TracksTheStoredRows(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, fromStyleID, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	base, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "base")

	from, err := db.GetStyleNodeClaimByNode(fromStyleID, "FLOW-SWAP")
	testutil.MustNoErr(t, err, "from claim")
	in := domain.InputFromClaim(*from)
	in.Source, in.CalledBy = domain.ClaimSourceHMI, "Press 400"
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	testutil.MustNoErr(t, err, "restamp")
	got, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "eng.FlowFingerprint")
	if got != base {
		t.Error("an attribution-only rewrite of the from claim moved the fingerprint")
	}
	// A content edit on a column the fingerprint still serialises. It used to
	// be UOPCapacity, which left the list when capacity stopped being a claim
	// fact: the catalog moving is not the flow moving, and a Core sync must not
	// invalidate a preview somebody is looking at.
	in.ReorderPoint++
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	testutil.MustNoErr(t, err, "edit from")
	fromEdited, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "eng.FlowFingerprint")
	if fromEdited == base {
		t.Error("a from-side content edit left the fingerprint unchanged")
	}
	// THE ROUTING SET MOVES NOTHING (owner, 2026-09-13). It is an offer list:
	// it says which nodes the position panel may put in front of an operator,
	// and nothing refuses a saved claim that names a node outside it. Adopting
	// a lane changes no stored flow and cannot change what a plan would do, so
	// invalidating every open preview on the press for one was a refusal
	// nobody could act on.
	rowID, err := db.UpsertRoutingNode(domain.CoreNodeKinds{}, processes.RoutingNodeInput{ProcessID: processID, CoreNodeName: "BUF-1", Role: domain.RoutingRoleSource, Origin: domain.RoutingOriginEngineer})
	testutil.MustNoErr(t, err, "routing row")
	withRow, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "eng.FlowFingerprint")
	if withRow != fromEdited {
		t.Error("a new routing row moved the fingerprint; the routing set is an offer list, not a flow")
	}
	testutil.MustNoErr(t, db.SetRoutingNodeEnabled(domain.CoreNodeKinds{}, processID, rowID, true, "eng"), "enable")
	got, err = eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "eng.FlowFingerprint")
	if got != withRow {
		t.Error("adopting a routing row moved the fingerprint; the routing set is an offer list, not a flow")
	}
}

// ── PARITY ───────────────────────────────────────────────────────────────────

// previewJSON is a preview with its fingerprint blanked, as bytes.
func previewJSON(t *testing.T, p *FlowPreview) string {
	t.Helper()
	cp := *p
	cp.Fingerprint = ""
	raw, err := json.Marshal(cp)
	testutil.MustNoErr(t, err, "marshal preview")
	return string(raw)
}

// TestFlowPreview_DraftEqualsSavedPreview is the pin that matters: for HK
// P400's style 7 (press-index) and style 11 (two-robot), the preview of the
// DRAFT — the style's own cells, in memory — and the preview after SaveFlow
// of those cells are byte-for-byte the same JSON on actions, order_count,
// findings, unresolved and preflight; only the fingerprint may differ. And
// the desktop's PreviewChangeoverPlan after the save lists the same actions.
//
// It used to run twice per style — once as the cells collapsed, which for these
// rows meant LOCKED (every plant claim carried a capacity), and once with the
// lock forced off so the draft path really expanded each cell. There is one
// path now, and it is the second one.
func TestFlowPreview_DraftEqualsSavedPreview(t *testing.T) {
	t.Parallel()
	for _, styleName := range []string{"PART SYN-A-S003", "PART SYN-A-S007"} {
		{
			t.Run(styleName, func(t *testing.T) {
				t.Parallel()
				db := testEngineDB(t)
				plant := testdb.SeedPlant(t, db, scenefixtures.A(), "Press A1")
				styleID, ok := plant.Styles[styleName]
				if !ok {
					t.Fatalf("HK P400 has no style %q; styles: %v", styleName, plant.Styles)
				}
				enableComposer(t, db, plant.ProcessID)
				eng := testEngine(t, db)
				coreNeverAnswers(t, eng)

				cells := cellsOf(t, db, styleID)
				if len(cells) != 2 {
					t.Fatalf("style %s has %d cells, the pull had 2", styleName, len(cells))
				}
				draft, err := eng.PreviewFlow(context.Background(), plant.ProcessID, FlowPreviewRequest{ToStyleID: styleID, Cells: cells})
				testutil.MustNoErr(t, err, "draft preview")
				saved, err := eng.SaveFlow(plant.ProcessID, FlowSaveRequest{Source: domain.ClaimSourceHMI, ToStyleID: styleID, Cells: cells, Fingerprint: draft.Fingerprint, CalledBy: "Press 400"})
				testutil.MustNoErr(t, err, "save")
				// THE STORED CELLS, RE-READ. A request carries the whole flow
				// now, so an empty one means "this style has no flow" — which
				// is a real and different preview, not "preview what is
				// stored". Reading them back is also the stronger assertion:
				// it proves the save round-tripped the cells, not just that
				// the planner is deterministic.
				after, err := eng.PreviewFlow(context.Background(), plant.ProcessID,
					FlowPreviewRequest{ToStyleID: styleID, Cells: cellsOf(t, db, styleID)})
				testutil.MustNoErr(t, err, "preview after save")

				if a, b := previewJSON(t, draft), previewJSON(t, after); a != b {
					t.Errorf("draft preview and saved preview differ:\n draft %s\n saved %s", a, b)
				}
				// The DTOs as landed, for the record (and the report).
				if rawPreview, err := json.Marshal(draft); err == nil {
					t.Logf("preview response: %s", rawPreview)
				}
				if rawSave, err := json.Marshal(saved); err == nil {
					t.Logf("save response: %s", rawSave)
				}
				if after.Fingerprint != saved.Fingerprint {
					t.Errorf("the save returned %q but the next preview computed %q", saved.Fingerprint, after.Fingerprint)
				}
				plan, err := eng.PreviewChangeoverPlan(plant.ProcessID, styleID)
				testutil.MustNoErr(t, err, "desktop preview")
				desktop := make([]interface{}, 0, len(plan.Actions))
				for _, a := range plan.Actions {
					desktop = append(desktop, changeover.ToPreviewAction(a))
				}
				got, err := json.Marshal(draft.Actions)
				testutil.MustNoErr(t, err, "json.Marshal")
				want, err := json.Marshal(desktop)
				testutil.MustNoErr(t, err, "json.Marshal")
				if string(got) != string(want) {
					t.Errorf("draft actions and the desktop preview after save differ:\n draft   %s\n desktop %s", got, want)
				}
			})
		}
	}
}

// TestSaveFlow_WritesACellTheEngineerHasConfigured is the retirement of the
// "locked cell", stated as behaviour.
//
// SaveFlow used to refuse to write any cell whose claim carried a value the
// composer does not show, so a node with a reorder point or a keep-staged flag
// was simply not the operator's to re-route. That refusal was standing in front
// of a guarantee Expand provides on its own — the unspoken columns are copied
// from the prior claim, or left alone by a nil pointer — which is pinned
// directly, on the real plant rows, by
// TestFlowCarryThrough_SaveLeavesEveryUnspokenColumnAlone.
//
// So the cell is written now, and the engineer's settings survive it. Both
// halves matter: writing without preserving would be the flattening the lock
// was there to prevent, and preserving without writing is the refusal.
func TestSaveFlow_WritesACellTheEngineerHasConfigured(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)

	// FLOW-SAME gets three settings an engineer would have made: two
	// replenishment policies and a changeover special. Not the evac columns —
	// changeover_evac_nodes and the carry-over disposition are refused by the
	// validator on a claim that marks no positions for clearance, and
	// changeover_evac_nodes is carried by the cell anyway, so neither would have
	// been a witness for carry-through.
	same, err := db.GetStyleNodeClaimByNode(toStyleID, "FLOW-SAME")
	testutil.MustNoErr(t, err, "get claim")
	in := domain.InputFromClaim(*same)
	in.ReorderPoint = 42
	in.LinesideSoftThreshold = 7
	// The third, keep_staged_node, is pointer-gated and not on the cell, so a save
	// that does not open the Advanced sheet can only preserve or destroy it.
	// The kept spare needs a staging node of its own: the scenario's other
	// claims share FLOW-STG, and a kept spot is dedicated to its line.
	in.InboundStaging, in.KeepStagedNode = "FLOW-SAME-SPOT", domain.Ptr("FLOW-SAME-SPOT")
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	testutil.MustNoErr(t, err, "configure the cell")

	fp, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "fingerprint")

	// The operator re-routes that very cell.
	var cells []domain.FlowCell
	for _, c := range cellsOf(t, db, toStyleID) {
		if c.CoreNodeName == "FLOW-SAME" {
			c.InboundSource = "FLOW-SRC-2"
		}
		cells = append(cells, c)
	}
	res, err := eng.SaveFlow(processID, FlowSaveRequest{Source: domain.ClaimSourceHMI,
		ToStyleID: toStyleID, Cells: cells, Fingerprint: fp, CalledBy: "Press 400",
	})
	testutil.MustNoErr(t, err, "save")
	if res.Written != len(cells) {
		t.Errorf("SaveFlow wrote %d of %d cells — a configured cell is not a cell the composer refuses", res.Written, len(cells))
	}

	after, err := db.GetStyleNodeClaimByNode(toStyleID, "FLOW-SAME")
	testutil.MustNoErr(t, err, "re-read claim")
	if after.InboundSource != "FLOW-SRC-2" {
		t.Errorf("the flow field was not written: inbound_source = %q, want FLOW-SRC-2", after.InboundSource)
	}
	if after.Source != domain.ClaimSourceHMI || after.CalledBy != "Press 400" {
		t.Errorf("the write was not attributed to the operator: source %q, called_by %q", after.Source, after.CalledBy)
	}
	// And the engineer's three, untouched.
	if after.ReorderPoint != 42 {
		t.Errorf("reorder_point = %d, want 42 — a composer save flattened a replenishment policy", after.ReorderPoint)
	}
	if after.KeepStagedNode != "FLOW-SAME-SPOT" {
		t.Errorf("keep_staged_node = %q: cleared by a composer save that never opened the Advanced sheet", after.KeepStagedNode)
	}
	if after.LinesideSoftThreshold != 7 {
		t.Errorf("lineside_soft_threshold = %d, want 7", after.LinesideSoftThreshold)
	}
}

// TestSaveFlow_PresetProvenanceIsPointerGated is U10's whole provenance
// design, in one test: a save that names a preset writes the two columns, and a
// save that does not leaves whatever is there ALONE.
//
// WHY THE SECOND HALF IS THE LOAD-BEARING ONE. Drift is computed from truth,
// which only works if the claim's "I came from v2" and the compare's "does it
// still look like v2" are INDEPENDENT answers. A save that overwrote the
// provenance with nothing would make every hand edit erase the lineage, and the
// Presets tab would then show a flow drifting away from a preset it no longer
// admits to having come from — which is to say it would show nothing at all.
//
// Expand writes eighteen columns unconditionally and these two only when they
// are set (domain/flow.go's pointer gate), so "left alone" here is a real
// property of the write path rather than a coincidence of this fixture.
func TestSaveFlow_PresetProvenanceIsPointerGated(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)

	cells := cellsOf(t, db, toStyleID)
	fp, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "fingerprint")

	presetID, version := int64(42), 3
	res, err := eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceAdmin, ToStyleID: toStyleID, Cells: cells, Fingerprint: fp, CalledBy: "s.brown",
		SourcePresetID: &presetID, SourcePresetVersion: &version,
	})
	testutil.MustNoErr(t, err, "save with provenance")

	after, err := db.ListStyleNodeClaims(toStyleID)
	testutil.MustNoErr(t, err, "list after the apply")
	if len(after) == 0 {
		t.Fatal("the apply wrote no claim")
	}
	for _, c := range after {
		if c.SourcePresetID == nil || *c.SourcePresetID != presetID {
			t.Errorf("%s · source_preset_id = %v, want %d", c.CoreNodeName, c.SourcePresetID, presetID)
		}
		if c.SourcePresetVersion == nil || *c.SourcePresetVersion != version {
			t.Errorf("%s · source_preset_version = %v, want %d", c.CoreNodeName, c.SourcePresetVersion, version)
		}
	}

	// THE HAND EDIT. Same flow, one field changed, and NOTHING said about a
	// preset — which is every save D1 has ever made.
	edited := cellsOf(t, db, toStyleID)
	for i := range edited {
		edited[i].OutboundDestination = "FLOW-DST"
	}
	_, err = eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceAdmin, ToStyleID: toStyleID, Cells: edited,
		Fingerprint: res.Fingerprint, CalledBy: "s.brown",
	})
	testutil.MustNoErr(t, err, "save without provenance")

	after, err = db.ListStyleNodeClaims(toStyleID)
	testutil.MustNoErr(t, err, "list after the hand edit")
	for _, c := range after {
		if c.SourcePresetID == nil || *c.SourcePresetID != presetID {
			t.Errorf("%s · a save that named no preset cleared the provenance: source_preset_id = %v",
				c.CoreNodeName, c.SourcePresetID)
		}
		if c.SourcePresetVersion == nil || *c.SourcePresetVersion != version {
			t.Errorf("%s · a save that named no preset cleared the version: %v",
				c.CoreNodeName, c.SourcePresetVersion)
		}
		// And the edit itself landed — otherwise this test would pass on a
		// save that did nothing at all.
		if c.OutboundDestination != "FLOW-DST" {
			t.Errorf("%s · outbound_destination = %q, want the hand edit", c.CoreNodeName, c.OutboundDestination)
		}
	}
}

// TestSaveFlow_ProvenanceIsNotInTheFingerprint pins why a preview and the save
// that follows it agree.
//
// A preview carries no provenance (it writes nothing, so there is nothing to
// record), and the save after it carries the preset's. If the two columns were
// in the fingerprint's column list, the save would then compute a different
// fingerprint from the one it was handed and every apply would answer 409
// stale — an apply modal that could never save anything.
func TestSaveFlow_ProvenanceIsNotInTheFingerprint(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)

	cells := cellsOf(t, db, toStyleID)
	fp, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "fingerprint")

	presetID, version := int64(7), 1
	res, err := eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceAdmin, ToStyleID: toStyleID, Cells: cells, Fingerprint: fp, CalledBy: "s.brown",
		SourcePresetID: &presetID, SourcePresetVersion: &version,
	})
	testutil.MustNoErr(t, err, "the apply must land on the preview's own fingerprint")

	// And the fingerprint AFTER the apply does not move when the same flow is
	// re-applied from a different version: the shape is what it hashes.
	v2 := 2
	if _, err := eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceAdmin, ToStyleID: toStyleID, Cells: cells, Fingerprint: res.Fingerprint, CalledBy: "s.brown",
		SourcePresetID: &presetID, SourcePresetVersion: &v2,
	}); err != nil {
		t.Errorf("re-applying the same shape from another version: %v", err)
	}
}

// TestPreviewFlow_EveryOrderNamesBothEnds is P1's server half.
//
// Both S9s read `Robot N · from → to · what`, and a sentence needs two ends. The
// wire used to carry a complex order's steps as a COUNT alone
// (`step_count: 3`), so the UI had the order's shape and neither end of it —
// which is why S9 could say "brings the new bin to PLN_02" and could not say
// from where.
//
// A leg with one end is not a sentence and the render layer drops it, so a
// regression here would not break a screen: it would quietly shorten the ORDERS
// column while the bar went on counting the orders that were planned. That is
// exactly the failure a test has to catch instead of a shot.
func TestPreviewFlow_EveryOrderNamesBothEnds(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)

	pv, err := eng.PreviewFlow(context.Background(), processID, FlowPreviewRequest{
		ToStyleID: toStyleID, Cells: cellsOf(t, db, toStyleID),
	})
	testutil.MustNoErr(t, err, "preview")
	if len(pv.Actions) == 0 {
		t.Fatal("the preview planned no action; this test would prove nothing")
	}
	orders := 0
	for _, a := range pv.Actions {
		for label, spec := range map[string]*changeover.PreviewSpec{
			"supply": a.SupplyOrder, "evac": a.EvacOrder,
		} {
			if spec == nil {
				continue
			}
			orders++
			if spec.From == "" {
				t.Errorf("%s · %s order names no From — the sentence cannot say where the bin comes from",
					a.CoreNodeName, label)
			}
			if spec.To == "" {
				t.Errorf("%s · %s order names no To — the sentence cannot say where the bin goes",
					a.CoreNodeName, label)
			}
			if spec.From == spec.To {
				t.Errorf("%s · %s order goes from %q to itself", a.CoreNodeName, label, spec.From)
			}
		}
	}
	if orders == 0 {
		t.Fatal("no action carried an order at all")
	}
	t.Logf("%d previewed orders, every one naming both ends", orders)
}

// ── HMI setup off: the floor writes no flow, a first one included ────────────
//
// A first flow from a recipe used to be let through a gated-off cell. With
// setup off the station offers only the styles an engineer made, so a
// first flow arriving from the HMI is refused like any other floor write —
// that is what stops a cell that is not set up from collecting a style per
// experiment. The desktop (admin) is never gated.
func TestSaveFlow_SetupOffRefusesAFirstFlowFromARecipe(t *testing.T) {
	t.Parallel()
	presetID, presetVer := int64(7), 1
	for _, tc := range []struct {
		name    string
		source  string
		wantErr bool
	}{
		{"from the HMI", domain.ClaimSourceHMI, true},
		{"from the desktop", domain.ClaimSourceAdmin, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, _, toStyleID := seedFlowScenario(t, db)
			eng := testEngine(t, db)
			cells := cellsOf(t, db, toStyleID)
			fresh, err := db.CreateStyle("FRESH-"+tc.name, "", processID)
			testutil.MustNoErr(t, err, "CreateStyle")
			fp, err := eng.FlowFingerprint(processID, fresh)
			testutil.MustNoErr(t, err, "fingerprint")
			_, err = eng.SaveFlow(processID, FlowSaveRequest{
				Source: tc.source, ToStyleID: fresh, Cells: cells, Fingerprint: fp, CalledBy: "Press 400",
				SourcePresetID: &presetID, SourcePresetVersion: &presetVer,
			})
			if gated := errors.Is(err, ErrFlowComposerDisabled); gated != tc.wantErr {
				t.Fatalf("err = %v; gate refusal = %v, want %v", err, gated, tc.wantErr)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("refused for another reason: %v", err)
			}
		})
	}
}

// THE ORDER OF THE REFUSALS, and it is the order an operator meets them in.
//
// The gate check moved INSIDE the transaction (it reads `stored`, which is the
// fingerprint pass's own rows), so it now sits after two guards it used to sit
// before. Both of those are still first, and both still say what they say:
//
//   - an ACTIVE CHANGEOVER is refused before anything, gate or no gate,
//     because a save during one is a different problem and its own sentence;
//   - a STALE FINGERPRINT is refused before the gate, because a save whose
//     rows moved under it is not a save whose gate anybody should be reasoning
//     about — and the operator's next action is to re-check the flow either
//     way.
func TestSaveFlow_R3_RefusalOrder(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	cells := cellsOf(t, db, toStyleID)
	presetID, presetVer := int64(7), 1

	// A STALE SAVE ON A GATED-OFF CELL IS STALE, not gated. Both are true; the
	// one the operator is told is the one they can act on.
	_, err := eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceHMI, ToStyleID: toStyleID, Cells: cells,
		Fingerprint: "stale", CalledBy: "Press 400",
		SourcePresetID: &presetID, SourcePresetVersion: &presetVer,
	})
	if !errors.Is(err, ErrFlowStale) {
		t.Errorf("stale + gate off: err = %v, want ErrFlowStale", err)
	}

	// AN ACTIVE CHANGEOVER IS REFUSED BEFORE THE TRANSACTION OPENS, so it
	// reaches the caller ahead of the gate and ahead of the fingerprint.
	if _, err := db.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state, called_by)
		VALUES (?, ?, 'active', 'test')`, processID, toStyleID); err != nil {
		t.Fatalf("insert changeover: %v", err)
	}
	fp, err := eng.FlowFingerprint(processID, toStyleID)
	testutil.MustNoErr(t, err, "fingerprint")
	_, err = eng.SaveFlow(processID, FlowSaveRequest{
		Source: domain.ClaimSourceHMI, ToStyleID: toStyleID, Cells: cells,
		Fingerprint: fp, CalledBy: "Press 400",
	})
	if !errors.Is(err, ErrChangeoverActive) {
		t.Errorf("changeover active + gate off: err = %v, want ErrChangeoverActive", err)
	}
}

// TestSaveFlow_StrictPackSurvivesASave: a produce claim with the pack cap on
// and a tolerance keeps both through both saves the composer makes. A save
// that never opened the Advanced sheet carries them from the prior (Expand); a
// save whose sheet was opened and applied sends them in the advanced block
// (FlowAdvanced, built on the desktop from composer-model.js
// ADVANCED_DEFAULTS), and a block that did not name them would write them off.
func TestSaveFlow_StrictPackSurvivesASave(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedFlowScenario(t, db)
	eng := testEngine(t, db)
	enableComposer(t, db, processID)

	same, err := db.GetStyleNodeClaimByNode(toStyleID, "FLOW-SAME")
	testutil.MustNoErr(t, err, "get FLOW-SAME")
	in := domain.InputFromClaim(*same)
	in.Role, in.StrictPack, in.PackTolerancePct = protocol.ClaimRoleProduce, true, 10
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	testutil.MustNoErr(t, err, "turn the cap on at FLOW-SAME")

	for _, tc := range []struct {
		name   string
		opened bool
	}{
		{"the sheet never opened", false},
		{"the sheet opened and applied", true},
	} {
		fp, err := eng.FlowFingerprint(processID, toStyleID)
		testutil.MustNoErr(t, err, "fingerprint")
		cells := cellsOf(t, db, toStyleID)
		for i := range cells {
			if cells[i].CoreNodeName != "FLOW-SAME" || !tc.opened {
				continue
			}
			stored, err := db.GetStyleNodeClaimByNode(toStyleID, "FLOW-SAME")
			testutil.MustNoErr(t, err, "get FLOW-SAME")
			cells[i].Advanced = domain.AdvancedOf(stored)
		}
		_, err = eng.SaveFlow(processID, FlowSaveRequest{Source: domain.ClaimSourceAdmin, ToStyleID: toStyleID,
			Cells: cells, Fingerprint: fp, CalledBy: "engineer"})
		testutil.MustNoErr(t, err, tc.name+": save")
		got, err := db.GetStyleNodeClaimByNode(toStyleID, "FLOW-SAME")
		testutil.MustNoErr(t, err, "get FLOW-SAME after")
		if !got.StrictPack || got.PackTolerancePct != 10 {
			t.Errorf("%s: strict_pack %v, tolerance %d after the save; a save must not write the cap or its tolerance off", tc.name, got.StrictPack, got.PackTolerancePct)
		}
	}
}
