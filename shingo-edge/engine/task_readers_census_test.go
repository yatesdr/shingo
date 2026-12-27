package engine

// task_readers_census_test.go: who reads a position's changeover task, and what
// each does while the task waits (domain.NodeTaskWaiting): the changeover has
// taken the position, the old robots still work it and nothing is ordered for
// it. A reader that has not thought of that takes "not switched" for "its robots
// are coming". The table is every reader in the station's tree; a new one fails
// until what it does with a waiting task is argued here.

import (
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"regexp"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/service"
	"shingoedge/store/processes"
)

// linksNone is what a reader that finds the task by one of its orders does.
const linksNone = "finds none: a waiting task links no order"

// nodeTaskReaders is every function that reads a changeover's node tasks,
// "<dir>/<file>:<func>", and what it does while the task waits. Each group
// names the tests that drive it there.
var nodeTaskReaders = map[string]string{
	// by an order the task links
	// PIN: TestAWaitingPosition_WhateverItsOldRobotsDoItWaits
	"engine/handler_bin_picked_up.go:advanceEvacDropOnPickup":      linksNone,
	"engine/release_load.go:changeoverLeg":                         linksNone,
	"engine/wiring_completion.go:clearStragglerSuccess":            linksNone,
	"engine/wiring_completion.go:handleOrphanedTaskOrderCompleted": linksNone,
	"engine/wiring_completion.go:stampStragglerFailure":            linksNone,
	"orders/manager_status.go:HandleSkipped":                       linksNone,

	// by the node, then by an order the task links
	// PIN: TestAWaitingPosition_WhateverItsOldRobotsDoItWaits
	"engine/wiring_completion.go:handleNodeOrderFailed":  "an old robot's failure marks nothing",
	"engine/wiring_completion.go:loadOrderCompletionCtx": "an old robot's completion advances nothing",

	// the planner, the one that ends the wait by itself
	// PIN: TestChangeoverStart_APositionIsPlannedOnceNothingOldWorksTheCell, TestChangeoverStart_TheMinutePassPlansAWaitingPosition
	// PIN: TestChangeoverAct_AskedAgainNamesOnlyTheWaitingPositions, TestOldOrders_WhatAChangeoverStillClears
	"engine/changeover_core_act.go:waitingTasks":          "names it",
	"engine/changeover_point.go:planClearPositions":       "plans it once no old robot works the line",
	"engine/changeover_point.go:planClearPositionsLocked": "claims it, once, and orders for it",
	"engine/changeover_applier.go:applyPlannedAction":     "orders for it once claimed",
	"engine/changeover_old_orders.go:oldOrdersOf":         "every old robot working the position is one the changeover still clears",
	"engine/changeover_point.go:changingNodesOf":          "one the changeover changes, by its situation",
	"engine/changeover_core_act.go:changedPositionsOf":    "its press's indexed positions are asked about, by its situation",

	// the makers of an order to a changing position
	// PIN: TestChangingTask_AnOpenTaskStillToChange, TestKeepSpot_AChangingPositionWaitingOnCoreAsksNothing
	"engine/changeover_core_act.go:changingTask":             "changing",
	"engine/follow_on_pickup.go:followOnOnPickup":            "Robot 3 brings the back nothing: the lift is an old robot's",
	"engine/keep_staged_keeper.go:changeoverHoldsSpot":       "asks nothing for the spot, and the tile says why",
	"engine/sequential_backfill.go:ensureSequentialBackfill": "no Order B",

	// the RELEASE doors, the board and the Orders page
	// PIN: TestChangeoverStart_NoReleaseWhileCoreActs, TestNodeSwapReady_AnswersAsTheTile
	"engine/release_load.go:loadChangeover":                  "the changeover's RELEASE is refused: it has not ordered its robots there",
	"engine/release_load.go:loadEnding":                      "the old robots' RELEASE is refused: they are being cleared",
	"engine/release_load.go:loadLeg":                         "the old robots' RELEASE is refused before the leg's kind is asked",
	"engine/release_load.go:loadPair":                        "an old pair is a pair: the task links neither leg",
	"engine/release_load.go:loadPairLegs":                    "the legs are the runtime's: the task links neither",
	"engine/release_load.go:loadReleaseSwapNodeTask":         "gives it to loadPairLegs",
	"engine/release_load.go:positionTask":                    "gives it to loadEnding",
	"engine/order_buttons.go:isLineRequest":                  "a refused order the task does not link is the line's own request",
	"service/release_render.go:nodeOfferRows":                "offers nothing",
	"service/station_service.go:NodeSwapReady":               "not ready",
	"service/station_service.go:adoptChangeoverParticipants": "the tile takes it, and says what the position waits for",
	"service/station_service.go:BuildView":                   "the tile takes it, and says what the position waits for",

	// the restart
	// PIN: TestChangeoverStart_NoReleaseWhileCoreActs
	"engine/changeover_restore.go:restoreChangeoverState": "finds no order to read it by, then asks the act again or plans what is clear",

	// what else a person, the line or the cutover asks at the position
	// PIN: TestAWaitingPosition_WhatItsReadersAnswer, TestAWaitingPosition_AHeldSideThatWaitsGetsNoLeg
	// PIN: TestAWaitingPosition_ARequestFromBeforeStartIsCalledOff
	"engine/changeover_sequential_order.go:heldLegBehind":                    "makes no leg: that is for a side planned and held",
	"engine/changeover_sequential_order.go:partnerLegUndelivered":            "holds nothing: a waiting partner has no leg",
	"engine/operator_ab_cycling.go:flipTargetReady":                          "the line may move there: nothing new is coming to wait for",
	"engine/operator_cancel_request.go:CancelRequest":                        "calls off a request made before START",
	"engine/operator_changeover_cutover.go:autoConfirmDeliveredLinkedOrders": "confirms nothing",
	"engine/operator_changeover_cutover.go:canCompleteChangeover":            "holds the cutover, naming the position",
	"engine/operator_changeover_cutover.go:completeCutoverLocked":            "gives it to cutoverBlockers, which holds the cutover as canCompleteChangeover does",
	"engine/operator_guards.go:changesNothingAt":                             "a change, by its situation",
	"engine/operator_guards.go:taskAt":                                       "gives it to changesNothingAt and CancelRequest",
	"engine/operator_node_changeover.go:ReplanChangeoverNode":                "Retry is refused",
	"engine/operator_node_changeover.go:loadChangeoverNode":                  "gives it to ReplanChangeoverNode",
	"service/release_render.go:OfferClaimsAt":                                "the entering style's claim",
	"service/station_robot_watch.go:RobotWatchOrders":                        "the old robots are watched",

	// the sim's operator
	// PIN: TestSimOperator_AChangeoverLegGoesWithPartsLeft
	"engine/sim_operator_bin_done.go:binNotDone": "presses an old robot's RELEASE, parts left or not, and the door refuses it",

	// a person ends the wait: Skip, Complete Station, CANCEL
	// PIN: TestAWaitingPosition_APersonEndsTheWait, TestForcedCutover_TheOldRobotsLeftThereAreNotReleased
	"engine/operator_node_changeover.go:SwitchNodeToTarget":       "ends it switched, or line_cleared at a drop",
	"engine/operator_node_changeover.go:openTaskAt":               "gives it to SwitchNodeToTarget",
	"engine/operator_changeover_cancel.go:cancelChangeoverWrites": "ends it cancelled",

	// the Changeover page, and a refused START
	// PIN: TestChangeoverRow_WhatAPositionWithNoOrderOffers, TestChangeoverStart_ARefusedStartIsSaidOnTheTiles
	// PIN: TestMarkStartRefused_OnlyWhileEveryPositionWaits
	"service/changeover_service.go:ListNodeTasks":        "gives it to the page",
	"www/handlers_changeover.go:buildChangeoverViewData": "the row says what it waits for, and offers Skip alone",
	"service/station_service.go:startRefusedAt":          "a START taken back left every task waiting: the tile says why Core refused",
	"store/processes/changeovers.go:MarkStartRefused":    "a START is taken back only while every changed position waits",

	// the store's own SQL: whether a task is there and what it changes, never how
	// far it is
	// PIN: TestUpdateChangeoverNodeTaskState_RefusesAMoveTheTableDoesNotHold, TestListChangeoverParticipants_LegacyFallback
	// PIN: TestIsChangeoverParticipant_PointQuery, TestListParticipantsWithStation_ResolvesPositionViaOwner
	// PIN: TestKeepStagedChangeover_ACutoverRestartsOnlyThePositionsItChanged, TestStyleDeleteImpact_CountsTheWholeCascade
	// PIN: TestClaim_DeleteRetiresWhenHistoryReferencesIt
	"store/processes/changeovers.go:UpdateChangeoverNodeTaskState": "names it in the refusal of a move the table does not hold",
	"store/processes/changeovers.go:legacyParticipantsFromTasks":   "takes part",
	"store/processes/changeovers.go:legacyIsParticipantFromTasks":  "takes part",
	"store/processes/changeovers.go:ListParticipantsWithStation":   "takes part, at its station",
	"store/processes/keeper_state.go:RestartChangedPositions":      "its keepers start again at the cutover, by its situation",
	"store/processes/styles.go:StyleDeleteImpact":                  "counted",
	"store/processes/claims.go:deleteClaim":                        "keeps the claims it names, retired",
}

// taskTableRe is SQL that reads the node tasks' table.
var taskTableRe = regexp.MustCompile(`\b(FROM|JOIN)\s+changeover_node_tasks\b`)

// readsNodeTasks is every function of the station's tree that reads a
// changeover's node tasks, and how: by calling a function that hands its caller
// a node task (a result naming NodeTask, so a new way to one is seen without
// being listed), or by SQL of its own. Left out: the store's own such functions,
// which are the reads, and the migrations, which run before any of it.
func readsNodeTasks(t *testing.T) map[string][]string {
	t.Helper()
	dirs := []string{"engine", "orders", "service", "www", "store", "store/processes"}
	gives := map[string]bool{}
	for _, dir := range dirs {
		funcDecls(t, "../"+dir, func(_ string, fn *ast.FuncDecl) {
			if fn.Type.Results == nil {
				return
			}
			ast.Inspect(fn.Type.Results, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == "NodeTask" {
					gives[fn.Name.Name] = true
				}
				return true
			})
		})
	}
	reads := map[string][]string{}
	for _, dir := range dirs {
		funcBodies(t, "../"+dir, func(site string, n ast.Node) {
			site = dir + "/" + site
			_, fn, _ := strings.Cut(site, ":")
			if strings.HasPrefix(site, "store/migration_") || (strings.HasPrefix(site, "store/") && gives[fn]) {
				return
			}
			switch n := n.(type) {
			case *ast.CallExpr:
				name := ""
				switch fun := n.Fun.(type) {
				case *ast.Ident:
					name = fun.Name
				case *ast.SelectorExpr:
					name = fun.Sel.Name
				}
				if gives[name] {
					reads[site] = append(reads[site], name)
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING && taskTableRe.MatchString(n.Value) {
					reads[site] = append(reads[site], "SQL")
				}
			}
		})
	}
	return reads
}

// byAnOrder are the reads that find a task by one of its orders.
var byAnOrder = map[string]bool{"FindChangeoverNodeTaskByOrderID": true, "GetChangeoverNodeTaskByEvacOrderID": true}

// TestNodeTaskReadersAreCensused: every reader of a changeover's node tasks is
// in the table with what it does while the task waits, and one listed as finding
// the task by its orders reads it no other way.
func TestNodeTaskReadersAreCensused(t *testing.T) {
	t.Parallel()
	reads := readsNodeTasks(t)
	found := map[string]int{}
	for site, how := range reads {
		found[site] = len(how)
		if nodeTaskReaders[site] == linksNone && slices.ContainsFunc(how, func(r string) bool { return !byAnOrder[r] }) {
			t.Errorf("%s reads its task by %v: it can meet one that waits, so say in the census what it does with it", site, how)
		}
	}
	checkCensus(t, "node task reader", found, nodeTaskReaders)
}

// waitingPosition is a two-robot pair at work and a changeover started over it
// whose act Core holds: the position waits, its old robots both parked at their
// waits. drop starts a style that does not use the position.
func waitingPosition(t *testing.T, drop bool) (*relHarness, *processes.Changeover) {
	t.Helper()
	h := newRelHarness(t)
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	h.steadyPair(spec)
	h.coreStagesAt("supply", 0)
	h.coreStagesAt("evac", 0)
	toID := h.nextStyle(spec)
	if drop {
		_, err := h.db.DB.Exec(`UPDATE style_node_claims SET core_node_name = ? WHERE style_id = ?`, fxPressB, toID)
		testutil.MustNoErr(t, err, "the next style runs another position")
	}
	coreFor(t, h.eng).holdActs(true)
	co, err := h.eng.StartChangeover(h.processID, toID, "test", "", true)
	testutil.MustNoErr(t, err, "START, confirmed")
	h.stillWaits(co, "after START")
	if got := h.positionTask(co).Situation; (got == "drop") != drop {
		t.Fatalf("fixture: the position's situation is %s, want drop: %v", got, drop)
	}
	return h, co
}

// stillWaits asserts the front node's task in co waits, with no order and no
// note, and that neither old leg finds it.
func (h *relHarness) stillWaits(co *processes.Changeover, when string) {
	h.t.Helper()
	tk := h.positionTask(co)
	if got := taskReads(tk); got != "waiting (supply none, evac none)" || tk.SkipNote != "" {
		h.t.Errorf("%s the position reads %s, note %q; want it waiting still, with no order", when, got, tk.SkipNote)
	}
	for _, leg := range h.legs {
		byOrder, _, orderErr := h.db.FindChangeoverNodeTaskByOrderID(leg.id)
		byEvac, evacErr := h.db.GetChangeoverNodeTaskByEvacOrderID(leg.id)
		if !errors.Is(orderErr, sql.ErrNoRows) || !errors.Is(evacErr, sql.ErrNoRows) {
			h.t.Errorf("%s the old %s finds the task that waits: %+v (%v), %+v (%v); want no row for either", when, leg.name,
				byOrder, orderErr, byEvac, evacErr)
		}
	}
}

// TestAWaitingPosition_WhateverItsOldRobotsDoItWaits: an old robot at a waiting
// position lifts its bin, finishes, fails or is ended or skipped by Core, and
// the task still waits: it is the changeover's, and that robot was never its.
// So at a position the new style swaps and at one it drops, whose task a removal
// of its own finishes at the lift, and one that found no bin finishes at once.
// cost: 10 leaves, each its own station and database driven to a waiting position: the readers under test are the engine's own handlers.
func TestAWaitingPosition_WhateverItsOldRobotsDoItWaits(t *testing.T) {
	t.Parallel()
	for name, does := range map[string]func(h *relHarness){
		"lifts the old bin": func(h *relHarness) { h.pickedUp("evac") },
		"finishes":          func(h *relHarness) { h.pickedUp("evac"); h.coreConfirms("evac") },
		"is ended by Core":  func(h *relHarness) { h.coreEnds("evac") },
		"fails for no bin":  func(h *relHarness) { h.coreRefuses("evac", string(protocol.TermNoBin)) },
		"is skipped by Core": func(h *relHarness) {
			h.handler.HandleOrderSkipped(&protocol.Envelope{}, &protocol.OrderSkipped{OrderUUID: h.order("evac").UUID,
				ErrorCode: string(protocol.TermNoSourceBin), Detail: "stub: every pickup empty"})
		},
	} {
		for _, drop := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, drop %v", name, drop), func(t *testing.T) {
				t.Parallel()
				h, co := waitingPosition(t, drop)
				was := h.order("evac").Status
				does(h)
				if is := h.order("evac").Status; is == was && !h.lifted[fxPress] {
					t.Fatalf("fixture: the old robot's order still reads %s", is)
				}
				h.stillWaits(co, "the old robot "+name+":")
			})
		}
	}
}

// TestAWaitingPosition_WhatItsReadersAnswer: what each other reader of a
// position's task answers while it waits.
func TestAWaitingPosition_WhatItsReadersAnswer(t *testing.T) {
	t.Parallel()
	h, co := waitingPosition(t, false)
	node, err := h.db.GetProcessNode(h.nodeID)
	testutil.MustNoErr(t, err, "the node")
	rt, err := h.db.GetProcessNodeRuntime(h.nodeID)
	testutil.MustNoErr(t, err, "its runtime")
	for _, c := range []struct{ asked, got, want string }{
		{"the cutover's gate", func() string {
			ok, blockers, err := h.eng.canCompleteChangeover(co.ID)
			return fmt.Sprint(ok, domain.BlockersToReasons(blockers), err)
		}(), "false [task at node " + fxPress + " in waiting] <nil>"},
		{"may the line move there", h.eng.flipTargetReady(node), ""},
		{"is a partner held for its leg", fmt.Sprint(h.eng.partnerLegUndelivered(co, node)), "false"},
		{"Retry", fmt.Sprint(h.eng.ReplanChangeoverNode(h.processID, h.nodeID)),
			"node " + fxPress + " is waiting: Retry is for a node whose orders failed or were never made"},
		{"the robots the board watches", func() string {
			watched, err := h.eng.stationService.RobotWatchOrders(h.stationID)
			return fmt.Sprint(len(watched), watched[h.order("evac").UUID] == h.leg("evac"), err)
		}(), "2 true <nil>"},
		{"the claim its tile runs on", func() string {
			claims, err := h.eng.stationService.OfferClaimsAt(node, rt)
			testutil.MustNoErr(t, err, "the tile's claims")
			return service.OfferClaim(claims).PayloadCode
		}(), fxPartNext},
	} {
		if c.got != c.want {
			t.Errorf("%s: %q, want %q", c.asked, c.got, c.want)
		}
	}
	testutil.MustNoErr(t, h.eng.orderMgr.TransitionOrder(h.leg("supply"), protocol.StatusDelivered, "stub: delivered"), "deliver")
	testutil.MustNoErr(t, h.eng.autoConfirmDeliveredLinkedOrders(co.ID), "the cutover's own confirms")
	if s := h.order("supply").Status; s != protocol.StatusDelivered {
		t.Errorf("the cutover confirmed an old robot's delivery at a waiting position: %s", s)
	}
	// Its part is made the running one after START, so the task alone says the
	// changeover changes it.
	_, err = h.db.DB.Exec(`UPDATE style_node_claims SET payload_code = ? WHERE style_id = ?`, fxPart, co.ToStyleID)
	testutil.MustNoErr(t, err, "the entering style's part")
	if g := newGuardReads(node); !h.eng.samePartUnder(g, node, *co.FromStyleID, co.ToStyleID) || h.eng.changesNothingAt(g, co, node) {
		t.Error("a waiting position both styles run for one part reads as left as it is; want it read as a change")
	}
	h.stillWaits(co, "asked by every reader,")
}

// TestAWaitingPosition_ARequestFromBeforeStartIsCalledOff: a REQUEST Core had
// not taken when the changeover started is still the line's own: its CANCEL
// calls both legs off, and the position waits on.
func TestAWaitingPosition_ARequestFromBeforeStartIsCalledOff(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	h.steadyPair(spec)
	coreFor(t, h.eng).holdActs(true)
	co := h.startOver(spec)
	h.stillWaits(co, "after START")
	if n, err := h.eng.CancelRequest(h.nodeID); err != nil || n != 2 {
		t.Errorf("CANCEL on the request = %d orders, %v; want both legs called off", n, err)
	}
	h.stillWaits(co, "its request called off,")
}

// TestAWaitingPosition_AHeldSideThatWaitsGetsNoLeg: the partner's new bin lands
// while the pulling side of a Sequential pair waits. The held leg's maker makes
// none: that is for a side planned and held (swap_required), and the planner
// orders for one that waits.
func TestAWaitingPosition_AHeldSideThatWaitsGetsNoLeg(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	h.sequentialAB(protocol.ClaimRoleProduce, true)
	coreFor(t, h.eng).holdActs(true)
	co := h.startPairOver()
	h.stillWaits(co, "after START")
	lands := seedOrderAt(t, h.db, h.partnerID, fxPressB, "uuid-partner", fxPartNext, protocol.StatusDelivered)
	_, err := h.db.DB.Exec(`UPDATE changeover_node_tasks SET state = ?, next_material_order_id = ?
		WHERE process_changeover_id = ? AND process_node_id = ?`, domain.NodeTaskStagingRequested, lands, co.ID, h.partnerID)
	testutil.MustNoErr(t, err, "the partner's leg")
	h.eng.heldLegAfterDelivery(lands, &h.partnerID, "delivered")
	h.stillWaits(co, "the partner's new bin landed,")
}

// TestAWaitingPosition_APersonEndsTheWait: Skip finishes a waiting position at
// once, at a drop as the clear line it wanted, and CANCEL ends it with the
// changeover. Nothing is ordered for it either way.
func TestAWaitingPosition_APersonEndsTheWait(t *testing.T) {
	t.Parallel()
	skip := func(h *relHarness) error { return h.eng.SwitchNodeToTarget(h.processID, h.nodeID) }
	for _, c := range []struct {
		name string
		drop bool
		tap  func(h *relHarness) error
		want domain.NodeTaskState
	}{
		{"Skip", false, skip, domain.NodeTaskSwitched},
		{"Skip at a drop", true, skip, domain.NodeTaskLineCleared},
		{"CANCEL", false, func(h *relHarness) error {
			core := coreFor(h.t, h.eng)
			core.orders = pickNothing
			core.holdActs(false)
			return h.eng.CancelChangeover(h.processID, true)
		}, domain.NodeTaskCancelled},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h, co := waitingPosition(t, c.drop)
			testutil.MustNoErr(t, c.tap(h), c.name)
			if got, want := taskReads(h.positionTask(co)), string(c.want)+" (supply none, evac none)"; got != want {
				t.Errorf("after %s the position reads %s, want %s", c.name, got, want)
			}
		})
	}
}
