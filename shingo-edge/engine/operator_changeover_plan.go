// operator_changeover_plan.go — changeover planning.
//
// Builds the changeoverPlan struct (consumed by StartProcessChangeover),
// runs the diff post-processor pipeline, and answers preview queries. A plan
// writes nothing; START makes a marked press's position rows only once it has
// decided (seatPlan, through planNodes).

package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

// The two refusals a caller can act on by name. Their WORDS are the ones
// planChangeover has always returned — the desktop preview and every test
// match on the text — and the identity is what the flow composer's endpoints
// map to 409: a draft previewed against the running style is refused the same
// way a saved one is, and the station shows the same sentence.
var (
	// ErrStyleAlreadyRunning is returned as "process is already running style N".
	ErrStyleAlreadyRunning = errors.New("process is already running style")
	// ErrChangeoverActive is returned verbatim.
	ErrChangeoverActive = errors.New("process already has an active changeover")
)

// changeoverPlan holds all pre-computed data needed to start a changeover.
// Built by planChangeover (read-only), consumed by StartProcessChangeover (mutations).
type changeoverPlan struct {
	process   *processes.Process
	style     *processes.Style
	diffs     []ChangeoverNodeDiff
	nodes     []processes.Node
	nodeTasks []processes.NodeTaskInput
	// participants is the node set the changeover physically touches —
	// superset of nodeTasks, frozen here at plan time.
	participants []domain.ParticipantInput
	// unresolvedParticipants names participants with no process_nodes row.
	// Advisory; see domain.Changeover.UnresolvedParticipants.
	unresolvedParticipants []string
	// tooling is the tool change's facts, computed from the ORIGINAL claim
	// lists rather than from the diffs; the planner reads them at each
	// position (toolingChangeover.at). See changeover_tooling.go.
	tooling toolingChangeover
	// places is rule 6's reading of both styles (placesFor), from the same
	// original lists, for the planner's spots.
	places changeoverPlaces
	// fromClaims and toClaims are those original lists: the outgoing (active)
	// style's claims and the incoming style's. The keep-staged spots are decided
	// from them, not from the diffs, because a press's fan-out replaces its claim
	// with per-position claims that keep no spot.
	fromClaims, toClaims []processes.NodeClaim
}

// planChangeover builds everything a changeover needs, writing nothing (the
// diffs, the node tasks, the participants and the tool change's facts), or
// returns the refusal of an invalid request, in changeover words. It reads
// the two styles' claims and hands them to planChangeoverFrom, the planner. A
// marked press position with no process_nodes row yet is planned as an
// unsaved node; START makes its row once it has decided (seatPlan), so the
// first changeover plans like the second.
// PIN: TestToolingFirstChangeoverPreviewsEveryPosition, TestToolingFirstChangeoverGivesEveryPositionAnOrder
func (e *Engine) planChangeover(processID, toStyleID int64) (*changeoverPlan, error) {
	process, err := e.db.GetProcess(processID)
	if err != nil {
		return nil, err
	}
	var fromClaims, toClaims []processes.NodeClaim
	if process.ActiveStyleID != nil {
		fromClaims, err = e.db.ListStyleNodeClaims(*process.ActiveStyleID)
		if err != nil {
			return nil, fmt.Errorf("list from-style claims: %w", err)
		}
	}
	toClaims, err = e.db.ListStyleNodeClaims(toStyleID)
	if err != nil {
		return nil, fmt.Errorf("list to-style claims: %w", err)
	}
	return e.planChangeoverFrom(processID, toStyleID, fromClaims, toClaims)
}

// planChangeoverFrom is the planner seam: everything planChangeover does, with
// the two styles' claims supplied by the caller, so the flow composer can plan
// a draft that exists only in a request body without writing it. The gates run
// here too, so a draft is refused in the same words as a saved style.
// fromClaims are the active style's claims (nil when no style runs); toClaims
// are the target's.
// PIN: TestPlanChangeoverFrom_AgreesWithPlanChangeover
func (e *Engine) planChangeoverFrom(processID, toStyleID int64, fromClaims, toClaims []processes.NodeClaim) (*changeoverPlan, error) {
	process, err := e.db.GetProcess(processID)
	if err != nil {
		return nil, err
	}
	if process.ActiveStyleID != nil && *process.ActiveStyleID == toStyleID {
		return nil, fmt.Errorf("%w %d", ErrStyleAlreadyRunning, toStyleID)
	}
	if _, err := e.db.GetActiveProcessChangeover(processID); err == nil {
		return nil, ErrChangeoverActive
	} else if err != sql.ErrNoRows {
		return nil, err
	}
	// toStyleID 0 is the style a mint is about to create (engine.previewMint):
	// its claims are the toClaims handed in and there is no row to check yet.
	// Only the preview passes 0; a changeover start always names a real style.
	var style *processes.Style
	if toStyleID != 0 {
		if style, err = e.db.GetStyle(toStyleID); err != nil {
			return nil, err
		}
		if style.ProcessID != processID {
			return nil, fmt.Errorf("target style %d does not belong to process %d", toStyleID, processID)
		}
	}

	// The tool change's facts, from the original claims: BuildChangeoverPlan
	// reads them at each position before the swap type. A tool change with no
	// staging picked is not refused: each new bin waits at its source until
	// Tooling done (toolChangeHoldAt).
	tooling := planToolingChangeover(fromClaims, toClaims)
	// One reading of the seats serves the diff pipeline and rule 12's reading
	// of the line (withLine), so the two cannot disagree about a seat.
	state := e.nodeStateAt(processID)
	diffs, err := e.applyChangeoverDiffPostProcessorsAt(processID, state, DiffStyleClaims(fromClaims, toClaims))
	if err != nil {
		return nil, err
	}
	// Participants first: they name every node the diffs touch, and resolving
	// the plan's nodes needs that whole set — not just the ones a mark names.
	participants := buildParticipants(diffs)
	nodes, unresolved, err := e.planNodes(processID, tooling, participants, false)
	if err != nil {
		return nil, err
	}

	nodeTasks := make([]processes.NodeTaskInput, 0, len(diffs))
	for _, diff := range diffs {
		state := "unchanged"
		switch diff.Situation {
		case SituationSwap, SituationEvacuate, SituationDrop, SituationAdd:
			state = "swap_required"
		}
		var fromClaimID, toClaimID *int64
		if diff.FromClaim != nil {
			id := diff.FromClaim.ID
			fromClaimID = &id
		}
		if diff.ToClaim != nil {
			id := diff.ToClaim.ID
			toClaimID = &id
		}
		nodeTasks = append(nodeTasks, processes.NodeTaskInput{
			ProcessID:    processID,
			CoreNodeName: diff.CoreNodeName,
			FromClaimID:  fromClaimID,
			ToClaimID:    toClaimID,
			Situation:    string(diff.Situation),
			State:        state,
		})
	}

	places := e.changeoverPlaces(fromClaims, toClaims).withLine(fromClaims, toClaims, state)
	places.arriving = e.liveArrivals(places, diffs, toClaims)

	return &changeoverPlan{
		process:   process,
		style:     style,
		diffs:     diffs,
		nodes:     nodes,
		nodeTasks: nodeTasks,

		participants: participants,

		unresolvedParticipants: unresolved,
		tooling:                tooling,
		places:                 places,
		fromClaims:             fromClaims,
		toClaims:               toClaims,
	}, nil
}

// planNodes is the process's nodes with every node the changeover acts on
// (resolveToolingNodes): one with no row is made one when materialize, else
// planned as an unsaved node; and the indexed-over participants still without
// a row (assertParticipantsResolve).
func (e *Engine) planNodes(processID int64, tooling toolingChangeover, participants []domain.ParticipantInput,
	materialize bool) ([]processes.Node, []string, error) {
	nodes, err := e.db.ListProcessNodesByProcess(processID)
	if err != nil {
		return nil, nil, err
	}
	if nodes, err = e.resolveToolingNodes(processID, tooling, participants, nodes, materialize); err != nil {
		return nil, nil, err
	}
	return nodes, assertParticipantsResolve(participants, nodes), nil
}

// applyChangeoverDiffPostProcessors is the changeover diff pipeline: every
// post-processor that rewrites the raw diff list before node-task creation, in
// an order that matters and is kept here:
//
//	1 the press-index Core-availability gate (refusePressIndexWhenCoreUnavailable)
//	2 every press position either style names, by one rule each (PlanPressPositions)
//	3 ApplyNodeState over the same node state as 2, after the positions so each is judged by its own seat;
//	  then, once Core's catalog has arrived, the sequential reuse shortcut, which must see an empty
//	  parked side already made Add
//
// Every Swap and Drop is aimed at its leaving claim's outbound; Core chooses
// by contents at the lift. A new post-processor joins this list and says where
// it sits. Tooling is no post-processor: the planner reads the tool change's
// facts at each position before it asks the swap type (planNodeActionIn).
func (e *Engine) applyChangeoverDiffPostProcessors(processID int64, diffs []ChangeoverNodeDiff) ([]ChangeoverNodeDiff, error) {
	return e.applyChangeoverDiffPostProcessorsAt(processID, e.nodeStateAt(processID), diffs)
}

// applyChangeoverDiffPostProcessorsAt is the pipeline over a reading of the
// seats the caller already holds (state, nodeStateAt's).
func (e *Engine) applyChangeoverDiffPostProcessorsAt(processID int64, state func(string) NodeState, diffs []ChangeoverNodeDiff) ([]ChangeoverNodeDiff, error) {
	if err := e.refusePressIndexWhenCoreUnavailable(diffs); err != nil {
		return nil, err
	}
	// One catalog, Core's, and one reading of the line for every carrier
	// question the passes ask (ridesBinAt), so no two can disagree.
	catalog := e.PayloadBinTypes()
	diffs = PlanPressPositions(diffs, catalog, state)
	diffs = ApplyNodeState(diffs, state)
	// After ApplyNodeState, so a parked side with no bin is brought one (Add)
	// rather than skipped as a reusable empty; a sequential diff is not a
	// press-index diff, so the press positions cannot see it. Only with Core's
	// catalog arrived: a skip acts on the answer, and before it every part reads
	// as riding anything.
	if e.payloadBinTypesKnown() {
		diffs = ApplySequentialReuseShortcut(diffs, catalog, state, e.activePullForDiffs(processID))
	}
	return diffs, nil
}

// refusePressIndexWhenCoreUnavailable returns an operator-readable refusal
// while Core's catalog has not arrived (payloadBinTypesKnown: no node list from
// Core yet) and any diff that is not Unchanged touches a press-index claim on
// either side: without the catalog the press positions cannot tell whether the
// entering part may ride the bins the index would leave it (ridesBinAt), and
// would plan the wrong choreography. PlanPressPositions asks that at positions
// of Drop and Add diffs too.
func (e *Engine) refusePressIndexWhenCoreUnavailable(diffs []ChangeoverNodeDiff) error {
	if e.payloadBinTypesKnown() {
		return nil
	}
	for _, d := range diffs {
		if d.Situation == SituationUnchanged {
			continue
		}
		if !d.FromClaim.IsPressIndex() && !d.ToClaim.IsPressIndex() {
			continue
		}
		return fmt.Errorf("changeover refused: Core not heard from yet; cannot determine bin types for an %s changeover at %s",
			domain.SwapModeWord(protocol.SwapModeTwoRobotPressIndex), d.CoreNodeName)
	}
	return nil
}

// PreviewChangeoverPlan returns the order plan StartProcessChangeover would
// execute, writing nothing, so the floor can see which orders fire on each node
// before committing; a refusal is Start's, verbatim. The keep-staged spots are
// read as Start reads them, so the legs shown are the legs Start builds (each
// leg's claim by requestClaim, legDiffs); Start's pre-dispatch cancel never
// touches a return off a spot, so the live rows here count the same spares.
func (e *Engine) PreviewChangeoverPlan(processID, toStyleID int64) (changeover.Plan, error) {
	plan, err := e.planChangeover(processID, toStyleID)
	if err != nil {
		return changeover.Plan{}, err
	}
	diffs, tooling, unknown, err := e.previewSpots(plan)
	if err != nil {
		return changeover.Plan{}, err
	}
	if len(unknown) > 0 {
		return changeover.Plan{}, errUnknownSpots(unknown)
	}
	return BuildChangeoverPlan(diffs, plan.nodes, e.cfg.AutoConfirm(), e.activePullSnapshot(plan.nodes), tooling, plan.places), nil
}

// previewSpots is plan's legs and tool change with every keep-staged spot
// decided as START decides it (legDiffs, withSpots): from the bins table's
// reads, less the spares orders already in flight take off a spot. Both
// previews plan through it (PreviewChangeoverPlan, PreviewFlow), so the legs
// they show are the legs START builds. unknown names the spots the table
// cannot answer for, on which START refuses (errUnknownSpots); with any, the
// plan's own legs and tool change come back undecided. A plan whose styles
// keep no spot reads nothing.
func (e *Engine) previewSpots(plan *changeoverPlan) ([]ChangeoverNodeDiff, toolingChangeover, []string, error) {
	spots := changeoverSpots(plan.fromClaims, plan.toClaims, plan.nodes)
	if len(spots) == 0 {
		return plan.diffs, plan.tooling, nil, nil
	}
	reads := e.readSpots(spots)
	if unknown := unknownSpots(spots, reads); len(unknown) > 0 {
		return plan.diffs, plan.tooling, unknown, nil
	}
	live, err := e.db.ListActiveOrders()
	if err != nil {
		return nil, toolingChangeover{}, nil, err
	}
	less := readsLessLeaving(reads, live, spots, nil)
	// As START decides them (withSpots): the spare a tool change takes, and
	// the leaving spare its leg carries out before its hold.
	return legDiffs(plan.diffs, less), plan.tooling.withSpots(less, spotReturns(spots, less, e.spotStops(spots))), nil, nil
}

// activePullForDiffs is activePullSnapshot for a caller that holds a process id
// rather than the node slice. An unreadable node list yields an empty map, which
// resolveSequentialActivePull reads as its tie-break — the same degraded answer
// the planner already takes everywhere else.
func (e *Engine) activePullForDiffs(processID int64) map[string]bool {
	nodes, err := e.db.ListProcessNodesByProcess(processID)
	if err != nil {
		log.Printf("changeover: list process nodes for %d while reading active pull: %v", processID, err)
		return nil
	}
	return e.activePullSnapshot(nodes)
}

// activePullSnapshot returns a CoreNodeName → bool map from the runtime
// rows of every process node passed in. Used by the planner so
// sequential changeover can decide which physical side is "active"
// (line currently pulling from it) vs "inactive". Nodes whose runtime
// row is missing or unreadable default to false; the planner's
// resolveSequentialActivePull tie-break handles the both-false case.
func (e *Engine) activePullSnapshot(nodes []processes.Node) map[string]bool {
	out := make(map[string]bool, len(nodes))
	for i := range nodes {
		rt, err := e.db.GetProcessNodeRuntime(nodes[i].ID)
		if err != nil || rt == nil {
			continue
		}
		out[nodes[i].CoreNodeName] = rt.ActivePull
	}
	return out
}

// buildParticipants derives the changeover's participants from the post-fan-out
// diffs: every diff node, Unchanged included, as a task-role participant (the
// gate admits an unchanged one whose part both styles run: changesNothingAt),
// plus every press-index extension position no diff covers, as indexed_over.
// An indexed_over position is traversed by the index motion but mints no order
// and owns no task, so only this set gates it. A loader produces no diff, so it
// is never a participant.
func buildParticipants(diffs []ChangeoverNodeDiff) []domain.ParticipantInput {
	taskNodes := make(map[string]bool, len(diffs))
	out := make([]domain.ParticipantInput, 0, len(diffs))
	for _, d := range diffs {
		if d.CoreNodeName == "" || taskNodes[d.CoreNodeName] {
			continue
		}
		taskNodes[d.CoreNodeName] = true
		out = append(out, domain.ParticipantInput{
			CoreNodeName: d.CoreNodeName,
			Role:         domain.ParticipantRoleTask,
		})
	}

	seen := make(map[string]bool, len(taskNodes))
	for _, d := range diffs {
		for _, claim := range []*processes.NodeClaim{d.FromClaim, d.ToClaim} {
			for _, position := range claim.DependentPositions() {
				if taskNodes[position] || seen[position] {
					continue
				}
				seen[position] = true
				out = append(out, domain.ParticipantInput{
					CoreNodeName:       position,
					Role:               domain.ParticipantRoleIndexedOver,
					OwningTaskCoreNode: d.CoreNodeName,
				})
			}
		}
	}
	return out
}

// assertParticipantsResolve is the plan-time assertion: the names of
// indexed_over participants whose core_node_name resolves to no process_nodes
// row, in plan order. Pure, over the node list planChangeover loaded, so
// PreviewChangeoverPlan surfaces it before commit. Advisory: it returns a list
// and refuses nothing (domain.Changeover.UnresolvedParticipants). Task-role
// participants are not reported: ChangeoverService.Create adds their rows in
// the same transaction. It checks row existence only.
func assertParticipantsResolve(participants []domain.ParticipantInput, nodes []processes.Node) []string {
	if len(participants) == 0 {
		return nil
	}
	known := make(map[string]bool, len(nodes))
	for i := range nodes {
		known[nodes[i].CoreNodeName] = true
	}
	var unresolved []string
	for _, p := range participants {
		if p.Role == domain.ParticipantRoleTask {
			continue
		}
		if p.CoreNodeName != "" && !known[p.CoreNodeName] {
			unresolved = append(unresolved, p.CoreNodeName)
		}
	}
	return unresolved
}
