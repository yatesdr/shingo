package plan

import (
	"database/sql"
	"fmt"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// complex_steps.go — the leg shape of a complex order: every step's node
// resolved to a concrete one (a group to a child, a blank pickup to a plant-wide
// source), with the carrier each dropoff puts down carried forward.

// stepReader is what BinAtNode reads: a node by name, and what stands on it.
type stepReader interface {
	GetNodeByDotName(name string) (*nodes.Node, error)
	ListBinsByNode(nodeID int64) ([]*bins.Bin, error)
}

// NodeByName is the one node door a walk may answer from a read of its own: a
// node by its dot-name, as store.DB.GetNodeByDotName answers it (the replay
// walk's walkNodes, or a complex attempt's read of its plan, dispatch's
// attemptNodes).
type NodeByName interface {
	GetNodeByDotName(name string) (*nodes.Node, error)
}

// StepNodesDB is the replay walk's one read of the nodes its steps name: every
// name in one statement, keyed by the name as asked, a name the store does not
// answer absent (store.DB.GetNodesByDotNames, which agrees with
// GetNodeByDotName).
// PIN: TestGetByDotNames_AgreesWithGetByDotName (store/nodes)
type StepNodesDB interface {
	GetNodesByDotNames(names []string) (map[string]*nodes.Node, error)
}

// walkNodes is one replay walk's read of the nodes its steps name
// (ReComplexSteps): every name in one statement at the walk's start, carried
// for the walk and dropped with it, answering the walk's own asks (StepNode,
// cartBeforeStepOver, unwallOwnPickups). A name the statement did not answer is
// absent (GetNodeByDotName's sql.ErrNoRows); a failed statement leaves every
// name to the store; a name no step names (a slot the walk has just chosen) is
// read from the store; a lane wait's node, an RDS point, is not read; copies
// are handed out. It holds only fields no planner call changes, since the
// planner writes nothing.
// PIN: TestWalkNodes_AnswerAsTheStoreDoes
type walkNodes struct {
	db     Reader
	asked  map[string]bool        // the names the steps name
	byName map[string]*nodes.Node // the statement's answers; nil when it failed
}

// readWalkNodes is the walk's one statement over the names steps name.
func readWalkNodes(db Reader, steps []Step) *walkNodes {
	w := &walkNodes{db: db, asked: map[string]bool{}}
	var names []string
	for _, s := range steps {
		if s.Node == "" || s.WaitKind == WaitKindLane || w.asked[s.Node] {
			continue
		}
		w.asked[s.Node] = true
		names = append(names, s.Node)
	}
	if found, err := db.GetNodesByDotNames(names); err == nil {
		w.byName = found
	}
	return w
}

// GetNodeByDotName is the store's door over the walk's read.
func (w *walkNodes) GetNodeByDotName(name string) (*nodes.Node, error) {
	if w.byName == nil || !w.asked[name] {
		return w.db.GetNodeByDotName(name)
	}
	n, ok := w.byName[name]
	if !ok {
		return nil, sql.ErrNoRows
	}
	c := *n
	return &c, nil
}

// ListBinsByNode is the store's: the walk carries nodes, not what stands on them.
func (w *walkNodes) ListBinsByNode(nodeID int64) ([]*bins.Bin, error) {
	return w.db.ListBinsByNode(nodeID)
}

// Planner is the planner's parts that choose a destination or shape legs, over
// one Reader and the one picker. It reads; it holds and writes nothing.
type Planner struct {
	db       Reader
	finder   *Finder
	resolver binresolver.NodeResolver
	dbg      func(string, ...any)
	// slotViews takes one read of a group for a door choosing a slot in it
	// (store.DB.DoorReads); nil asks the store per child (SetSlotViews).
	slotViews func(groupID int64, l *nodes.DoorLine) Reader
}

// SetSlotViews gives the planner its door view. Set once, where it is built; a plan
// package cannot name the store that makes one.
func (p *Planner) SetSlotViews(fn func(groupID int64, l *nodes.DoorLine) Reader) { p.slotViews = fn }

// NewPlanner builds the planner over the reader and the picker it shares with
// its caller: one picker, so complex sourcing cannot drift from simple sourcing.
// resolver may be nil, as it may for the picker.
func NewPlanner(db Reader, finder *Finder, resolver binresolver.NodeResolver, dbg func(string, ...any)) *Planner {
	return &Planner{db: db, finder: finder, resolver: resolver, dbg: dbg}
}

func (p *Planner) debug(format string, args ...any) {
	if p.dbg != nil {
		p.dbg(format, args...)
	}
}

// ComplexSteps validates and resolves all steps, returning concrete node
// names. It sends nothing on failure: the caller decides (intake may queue on a
// capacity error, classified by dispatch's classifyResolutionError; the scanner
// replay re-runs resolution each tick). An error reads "step N: <reason>",
// with the resolver's own substring kept so the capacity classification still
// matches. need carries the order's PayloadCode, its Asker and its ProcessNode
// (who asks, which the strict fence reads); each step's SetDownNode is derived
// here.
func (p *Planner) ComplexSteps(steps []protocol.ComplexOrderStep, need Need) ([]Step, error) {
	defer observe(p.db, "complex-steps")()
	payloadCode, asker := need.PayloadCode, need.Asker
	var resolved []Step
	// The carrier the most recently resolved pickup is holding, which is the one
	// the next dropoff puts down: its type for the bin-type fence, its part for
	// the group pick's pins (cartStatement). stepNodeAt's carrier-type note says
	// why the dropoff cannot work this out for itself at intake.
	var cart *bins.Bin
	var drops []groupDrop
	// The waits held where the pickup after them lifts from a node group: each
	// takes that pickup's slot once the walk has resolved it (takePickupSlots).
	var held []int
	for i, step := range steps {
		// Where this leg's carrier is going, for the pickup that has not
		// happened yet (NextDropoffNode).
		nextDrop := NextDropoffNode(steps, i)
		switch step.Action {
		case protocol.ActionPickup, protocol.ActionDropoff:
			// A dropoff names a node here: intake refuses one that does not
			// (dispatch/complex_intake.go), and intake is this walk's caller.
			stepOrderPayload := payloadCode
			if step.Action == protocol.ActionDropoff {
				stepOrderPayload = DropPayload(i, step.PayloadCode, payloadCode,
					func(j int) bool { return steps[j].Action == protocol.ActionPickup },
					func(j int) bool { return steps[j].Empty })
			}
			nodeName, group, err := p.StepNode(step, stepOrderPayload,
				Need{PayloadCode: payloadCode, Asker: asker, ProcessNode: need.ProcessNode, SetDownNode: nextDrop,
					underWait: heldJustBefore(held, len(resolved))}, cart)
			if err != nil {
				return nil, fmt.Errorf("step %d: %w", i, err)
			}
			// A group drop that would wall this plan's own later pickup is
			// re-asked once every step has its slot (unwallOwnPickups).
			if step.Action == protocol.ActionDropoff && group != "" {
				drops = append(drops, groupDrop{i: len(resolved), group: group,
					payload: StepPayload(step, stepOrderPayload),
					stated:  cartStatement(cart, payloadCode, StepPayload(step, stepOrderPayload))})
			}
			if step.Action == protocol.ActionPickup {
				cart = BinAtNode(p.db, nodeName)
			}
			resolved = append(resolved, Step{Action: step.Action, Node: nodeName, Group: group, Empty: step.Empty,
				PayloadCode: step.PayloadCode, BinID: step.BinID, SpareNode: step.SpareNode, ElseFrom: step.ElseFrom,
				IfThere:       step.IfThere,
				ExclusiveSlot: step.ExclusiveSlot})
		case protocol.ActionWait:
			// Wait may include a node (drive-to-and-hold), resolved if present;
			// otherwise a bare wait (a split point only). The author's kind is
			// carried, not re-derived: the station stamped who owns its wait, and
			// a fence seeing no stamp would read it as the station's only by the
			// drain-window default.
			if step.Node != "" {
				w, atPickup, err := p.waitStep(steps, i, payloadCode,
					Need{Asker: asker, ProcessNode: need.ProcessNode, SetDownNode: nextDrop})
				if err != nil {
					return nil, fmt.Errorf("step %d: %w", i, err)
				}
				if atPickup {
					held = append(held, len(resolved))
				}
				resolved = append(resolved, w)
			} else {
				resolved = append(resolved, Step{Action: protocol.ActionWait, WaitKind: step.WaitKind, Purpose: step.Purpose})
			}
		default:
			return nil, fmt.Errorf("step %d: unknown step action: %s", i, step.Action)
		}
	}
	takePickupSlots(resolved, held)
	if _, err := p.unwallOwnPickups(p.db, resolved, drops, asker); err != nil {
		return nil, err
	}
	return resolved, nil
}

// A wait at a group holds where its pickup lifts: a robot cannot stand at a
// group, so a station wait followed by a pickup at the same group takes the
// slot the pickup resolves to, by the pickup's own rules, and the wait and the
// lift name one member (a 2-Robot Swap with No staging fed from a group). A
// wait at a plain node, or one whose pickup is elsewhere, resolves by itself;
// a wait or pickup naming a lane is refused (stepNodeAt). When the pair's slot
// is in a lane, the lane's gate goes in front of the wait (dispatch's
// spliceLaneWait), and a pickup a wait is held under digs a buried bin out
// first (Need.underWait).
// PIN: TestDispatcher_ComplexOrder_AWaitAtAGroupHoldsWhereItsPickupLifts (dispatch)
// PIN: TestDispatcher_ComplexOrder_AWaitAtAGroupMovesWithItsPickup (dispatch)

// waitHeldAtPickup reports whether wait is held where next, the step right after
// it, lifts: a station wait naming a node, then a pickup, of one group by name (a
// step's group is its Group stamp when it has one, else its node). It reads
// nothing: whether that name is a node group is the caller's to know, from the
// node's row (resolvesGroup) or from the wait's Group stamp, which only this
// file writes on a wait: a group's resolution (stepNodeAt) and takePickupSlots.
func waitHeldAtPickup(wait, next Step) bool {
	return wait.Action == protocol.ActionWait && protocol.IsStationWaitKind(wait.WaitKind) && wait.Node != "" &&
		next.Action == protocol.ActionPickup && groupName(wait) == groupName(next)
}

// WaitsUnderItsLift reports whether wait, a resolved step, holds the robot
// under the bin next lifts: a station wait at the very node of the pickup right
// after it. It is the shape the group's wait takes once it has its pickup's slot
// (takePickupSlots), and the one a wait at a plain spot always had. Read after
// resolution, by node: the robot is sent to wait.Node, and the lane gate keys on
// where the robot goes (dispatch's spliceLaneWait).
func WaitsUnderItsLift(wait, next Step) bool {
	return wait.Action == protocol.ActionWait && protocol.IsStationWaitKind(wait.WaitKind) && wait.Node != "" &&
		next.Action == protocol.ActionPickup && next.Node == wait.Node
}

// groupName is the name a step was resolved from: its Group stamp, else its node.
func groupName(s Step) string {
	if s.Group != "" {
		return s.Group
	}
	return s.Node
}

// wireStep is a request step as waitHeldAtPickup reads it: a request carries no
// Group stamp.
func wireStep(s protocol.ComplexOrderStep) Step {
	return Step{Action: s.Action, Node: s.Node, WaitKind: s.WaitKind}
}

// resolvesGroup reports whether a step at node is resolved across a node group to
// one of its slots (stepNodeAt): node is a node group, and the planner has a
// resolver to resolve it with.
func (p *Planner) resolvesGroup(node *nodes.Node) bool {
	return node.IsSynthetic && node.NodeTypeCode == protocol.NodeClassNGRP && p.resolver != nil
}

// waitStep resolves intake's wait at steps[i], which names a node. A wait held
// where its pickup lifts from a node group is not resolved by itself: it keeps
// the group's name, and atPickup says so, until the walk has resolved the pickup
// and takePickupSlots gives it that slot. Any other wait resolves by itself
// (nil carrier: a wait puts nothing down, so there is nothing for the bin-type
// fence to narrow on), on the one read of its node either way.
func (p *Planner) waitStep(steps []protocol.ComplexOrderStep, i int, payloadCode string, leg Need) (w Step, atPickup bool, err error) {
	step := steps[i]
	w = Step{Action: protocol.ActionWait, WaitKind: step.WaitKind, Purpose: step.Purpose}
	if i+1 >= len(steps) || !waitHeldAtPickup(wireStep(step), wireStep(steps[i+1])) {
		w.Node, w.Group, err = p.StepNode(step, payloadCode, leg, nil)
		return w, false, err
	}
	node, rerr := p.db.GetNodeByDotName(step.Node)
	if rerr != nil {
		return w, false, fmt.Errorf("node %q not found", step.Node)
	}
	if p.resolvesGroup(node) {
		w.Node, w.Group = step.Node, step.Node
		return w, true, nil
	}
	if node.IsSynthetic && node.NodeTypeCode == protocol.NodeClassLANE {
		// The pickup it is held under names the lane as its source, and that is
		// the refusal that says what to name instead (stepNodeAt).
		return w, false, fmt.Errorf("%s: %q", protocol.MsgLaneIsNotASource, step.Node)
	}
	w.Node, w.Group, err = p.stepNodeAt(node, step, payloadCode, leg, nil)
	return w, false, err
}

// takePickupSlots gives each wait at an index in held the node and Group stamp
// of the pickup right after it, as the walk resolved that pickup: the one lookup
// the two steps share. It reports whether any wait moved.
func takePickupSlots(steps []Step, held []int) bool {
	moved := false
	for _, i := range held {
		next := steps[i+1]
		if steps[i].Node != next.Node || steps[i].Group != next.Group {
			steps[i].Node, steps[i].Group = next.Node, next.Group
			moved = true
		}
	}
	return moved
}

// ReComplexSteps walks an already-resolved step list and
// re-resolves any step whose node still references a synthetic NGRP.
// Used by DispatchPreparedComplex on the scanner replay path: when
// intake queued an order because the NGRP was saturated, the original
// NGRP names sit in stepsJSON until a later tick succeeds.
//
// Returns:
//   - newSteps: resolution-applied step list (concrete child names
//     where NGRP resolution succeeded).
//   - changed: true if any step's Node value changed from the input.
//     The dispatcher persists the new stepsJSON when changed=true so
//     subsequent ticks don't redo the resolution work and so claim
//     proceeds against the locked-in children.
//   - err: the first resolution error encountered. Caller distinguishes
//     capacity (queue, retry next tick), buried (replay reshuffle), and
//     other errors (fail) via classifyResolutionError.
func (p *Planner) ReComplexSteps(steps []Step, need Need) (newSteps []Step, changed bool, err error) {
	asker := need.Asker
	defer observe(p.db, "complex-steps-replay")()
	// The walk's one read of the nodes its steps name (walkNodes), for the walk
	// and its helpers below; dropped when it returns.
	w := readWalkNodes(p.db, steps)
	newSteps = make([]Step, 0, len(steps))
	var drops []groupDrop
	var held []int // the waits that take their pickup's slot, as at intake
	for i, step := range steps {
		if step.Node == "" {
			newSteps = append(newSteps, step)
			continue
		}
		if step.WaitKind == WaitKindLane {
			// A lane wait is exempt by name: its node is an RDS map point, not a
			// Core node (PropGroupWaitPoints), so the lookup below would take the
			// "node vanished" arm for the right outcome by a branch meaning
			// something else, and a gate point colliding with a Core node name
			// would be re-resolved into a storage slot.
			newSteps = append(newSteps, step)
			continue
		}
		node, lookupErr := w.GetNodeByDotName(step.Node)
		if lookupErr != nil || node == nil {
			// Node vanished from Core — unrecoverable. Fall through to
			// the original step; the claim path will surface a usable
			// error.
			newSteps = append(newSteps, step)
			continue
		}
		if !(node.IsSynthetic && node.NodeTypeCode == protocol.NodeClassNGRP) {
			// Already a concrete node — no re-resolution needed. A wait chosen
			// from a group still follows its pickup: the pass that makes the
			// pickup's choice again (asIntent) moves the wait with it.
			if step.Group != "" && heldAt(steps, i) {
				held = append(held, i)
			}
			newSteps = append(newSteps, step)
			continue
		}
		if heldAt(steps, i) {
			// A wait at the group its pickup lifts from takes the pickup's slot,
			// not one of its own (takePickupSlots).
			held = append(held, i)
			newSteps = append(newSteps, step)
			continue
		}
		// Step still references an NGRP; re-attempt resolution.
		rebuilt, drop, rerr := p.reResolveGroupStep(w, steps, newSteps, i, node, need, held)
		if rerr != nil {
			return steps, false, fmt.Errorf("step %d: %w", i, rerr)
		}
		if drop != nil {
			drops = append(drops, *drop)
		}
		if rebuilt.Node != step.Node {
			changed = true
		}
		newSteps = append(newSteps, rebuilt)
	}
	if takePickupSlots(newSteps, held) {
		changed = true
	}
	moved, err := p.unwallOwnPickups(w, newSteps, drops, asker)
	if err != nil {
		return steps, false, err
	}
	return newSteps, changed || moved, nil
}

// reResolveGroupStep is ReComplexSteps' arm for step i, which still names node
// group node: the step re-resolved (its node, the group, and for a drop the
// stamp and the credit it rides with), the group drop unwallOwnPickups asks again
// (nil for none), or the resolution error the walk returns. newSteps is the
// walk's plan before step i.
func (p *Planner) reResolveGroupStep(w *walkNodes, steps, newSteps []Step, i int, node *nodes.Node, need Need,
	held []int) (Step, *groupDrop, error) {
	step := steps[i]
	payloadCode, asker := need.PayloadCode, need.Asker
	// Carry Empty so the produce empty-leg distinction survives replay
	// re-resolution.
	ps := protocol.ComplexOrderStep{Action: step.Action, Node: step.Node, Empty: step.Empty,
		PayloadCode: step.PayloadCode, BinID: step.BinID, ExclusiveSlot: step.ExclusiveSlot}
	// Same carrier question as intake, asked of the already-resolved list.
	// The resolver would derive one from the asker here (this path has a real
	// order), but a complex PARENT owns legs rather than cargo — its bin_id is
	// NULL by design and its holds can name two carriers at once — so the
	// paired pickup is the better answer and this prefers it.
	stepOrderPayload := payloadCode
	if step.Action == protocol.ActionDropoff {
		stepOrderPayload = DropPayload(i, step.PayloadCode, payloadCode,
			func(j int) bool { return steps[j].Action == protocol.ActionPickup },
			func(j int) bool { return steps[j].Empty })
	}
	cart := p.cartBeforeStepOver(w, steps, i)
	leg := Need{PayloadCode: payloadCode, Asker: asker, ProcessNode: need.ProcessNode,
		SetDownNode: NextDropoffStep(steps, i), underWait: heldJustBefore(held, i)}
	var traded map[string]Credit
	if need.Order != 0 && step.Action == protocol.ActionDropoff {
		leg.trade, traded = p.tradeAt(need, append(append([]Step(nil), newSteps...), steps[i:]...), i)
	}
	newName, group, resolveErr := p.stepNodeOver(w, ps, stepOrderPayload, leg, cart)
	// A group drop that would wall this plan's own later pickup is re-asked,
	// on replay as at intake, once every step has its slot (unwallOwnPickups).
	var drop *groupDrop
	if resolveErr == nil && step.Action == protocol.ActionDropoff && group != "" {
		drop = &groupDrop{i: len(newSteps), group: group,
			payload: StepPayload(ps, stepOrderPayload),
			stated:  cartStatement(cart, payloadCode, StepPayload(ps, stepOrderPayload))}
	}
	var vacate *Vacate
	var credit *Credit
	if c, ok := traded[newName]; ok && resolveErr == nil {
		// The swap on the cart's own pinned home: stamped where the one credit
		// stamps a fungible drop (StampOf), and a Standing credit rides the step
		// to the hand's slot claim, as the gates hand it on (Step.Credit).
		vacate = StampOf(newName, true, c)
		if c.By == CreditStanding {
			credit = &c
		}
	}
	if resolveErr != nil {
		// THE VACATED-SLOT RULE, WHERE THIS WOULD WAIT. A group drop with no
		// free child may still land on the child a committed lift empties first.
		// Only on capacity, and only with the order in hand (the dispatch pass):
		// intake does not ask it, since the pair is not formed there yet.
		if need.Order == 0 || step.Action != protocol.ActionDropoff || CapacityShape(resolveErr) == "" {
			return Step{}, nil, resolveErr
		}
		sofar := append(append([]Step(nil), newSteps...), steps[i:]...)
		name, st, c := p.VacatedGroupChild(need, sofar, i, node)
		if name == "" {
			return Step{}, nil, resolveErr
		}
		newName, group, vacate = name, step.Node, st
		if c.By == CreditStanding {
			credit = &c
		}
	}
	// The rebuild drops any stamp the step carried: it names a node this
	// resolve may have moved off. A stamp only this resolve just granted rides.
	// Who owns a wait survives the rebuild (WaitKind, WaitLane): only the node
	// is re-resolved.
	return Step{Action: step.Action, Node: newName, Group: group, Empty: step.Empty,
		PayloadCode:   step.PayloadCode,
		BinID:         step.BinID,
		SpareNode:     step.SpareNode,
		ElseFrom:      step.ElseFrom,
		IfThere:       step.IfThere,
		ExclusiveSlot: step.ExclusiveSlot,
		WaitKind:      step.WaitKind,
		Purpose:       step.Purpose,
		KeepWait:      step.KeepWait,
		WaitLane:      step.WaitLane,
		WaitGroup:     step.WaitGroup,
		Vacate:        vacate,
		Anchor:        step.Anchor,
		Credit:        credit,
		Sent:          step.Sent,
		From:          step.From}, drop, nil
}

// tradeAt is the group pick's first rung for set-down i of need.Order's plan
// (steps, the walk's plan so far), and the credits it found, by member: the
// swap on the cart's own pinned home (binresolver.GroupResolver.Trade). A
// member is traded when ClearAtStep clears it for this set-down with a credit
// a gate takes: a grant the final-drop gate re-asks and admits on its stamp
// (Grants; StampOf writes one on a fungible drop), or the sibling waiting
// standing on it (b2, unstamped). Anything else is no trade, so the gates do
// not revert what the pick chose; nor is a member another set-down of this
// plan targets (tripSetsDownAt's rule; the reserve holds one slot per
// set-down).
func (p *Planner) tradeAt(need Need, steps []Step, i int) (binresolver.TradeFunc, map[string]Credit) {
	traded := map[string]Credit{}
	return func(child *nodes.Node) ([]int64, bool) {
		if setsDownElsewhere(steps, i, child.Name) {
			return nil, false
		}
		c := p.ClearAtStep(need, steps, i, child.Name)
		var vacating []int64
		switch {
		case c.Grants() && StampOf(child.Name, true, c) != nil:
			vacating = []int64{c.Bin}
			if c.By == CreditOwn {
				vacating = c.Taken
			}
		case c.By == CreditStanding:
			vacating = []int64{c.Bin}
		default:
			return nil, false
		}
		traded[child.Name] = c
		return vacating, true
	}, traded
}

// setsDownElsewhere reports whether a set-down of steps other than step i
// targets node: that set-down holds the node's slot (tradeAt,
// VacatedGroupChild).
func setsDownElsewhere(steps []Step, i int, node string) bool {
	for j, s := range steps {
		if j != i && s.Action == protocol.ActionDropoff && s.Node == node {
			return true
		}
	}
	return false
}

// heldAt is waitHeldAtPickup for steps[i] and the step after it.
func heldAt(steps []Step, i int) bool {
	return i+1 < len(steps) && waitHeldAtPickup(steps[i], steps[i+1])
}

// ownHeldEmptyIn is the slot of an empty carrier orderID holds by reservation
// in group (a member slot of it, or a slot of one of its lanes), standing where
// a robot can reach it; "" when it holds none there, or at intake, where there
// is no order yet (orderID 0). Asked only when the finder found no empty for a
// pickup a wait is held under, so it reads nothing on any other path.
// PIN: TestDispatcher_ComplexOrder_AWaitInALaneDigsItsBinOutFirst (dispatch)
func (p *Planner) ownHeldEmptyIn(group *nodes.Node, orderID int64) string {
	if orderID == 0 {
		return ""
	}
	ids, err := p.db.BinsReservedByOrder(orderID)
	if err != nil {
		return ""
	}
	for _, id := range ids {
		b, err := p.db.GetBin(id)
		if err != nil || b == nil || b.PayloadCode != "" || b.NodeID == nil {
			continue
		}
		slot, err := p.db.GetNode(*b.NodeID)
		if err != nil || slot == nil || slot.ParentID == nil {
			continue
		}
		in := *slot.ParentID == group.ID
		if !in {
			lane, lerr := p.db.GetNode(*slot.ParentID)
			in = lerr == nil && lane != nil && lane.NodeTypeCode == protocol.NodeClassLANE &&
				lane.ParentID != nil && *lane.ParentID == group.ID
		}
		if !in {
			continue
		}
		if ok, aerr := p.db.IsSlotAccessible(slot.ID); aerr != nil || !ok {
			continue
		}
		return slot.Name
	}
	return ""
}

// heldJustBefore reports whether the step at index i is the pickup a held wait
// stands under: the last wait the walk held is the step before it.
func heldJustBefore(held []int, i int) bool {
	return len(held) > 0 && held[len(held)-1] == i-1
}

// StepPayload is the payload THIS step's bin selection resolves against. A leg
// may name its own, and one kind does: the refill leg of a changeover swap,
// whose order carries the from-style payload because its opening pickup finds
// the bin on the line, while the carrier it fetches suits the arriving style.
// Marking the leg Empty drops the full-bin content match but not bin-type
// compatibility, which resolves against the payload that reaches
// PayloadBinTypeRuleArm. Every other step gets the order's payload.
// PIN: TestStepPayload_StepOverridesTheOrder (dispatch)
func StepPayload(step protocol.ComplexOrderStep, orderPayload string) string {
	if step.PayloadCode != "" {
		return step.PayloadCode
	}
	return orderPayload
}

// ResolvedStepPayload is StepPayload for the resolved form, and it sits here
// rather than beside its caller so the two spellings of one rule cannot drift.
// Step carries the payload through a replay precisely so the answer
// survives; reading the order's payload instead is how a changeover leg ends up
// sourcing the style being left.
func ResolvedStepPayload(step Step, orderPayload string) string {
	if step.PayloadCode != "" {
		return step.PayloadCode
	}
	return orderPayload
}

// DropPayload is the payload a dropoff at step i asks its group with: its own,
// if it names one; none, if the carrier it puts down is empty (the nearest
// pickup ahead of it is an Empty pickup); otherwise the order's. An empty may
// be stored wherever an empty may stand (payloadAllowedAt passes an empty
// payload); a full set down mid-route carries the order's payload and is
// fenced by it. pickupEmpty(j) answers whether step j is an Empty pickup, so
// the request's steps and the resolved plan share this walk.
// PIN: TestDropPayload
func DropPayload(i int, stepPayload, orderPayload string, isPickup, pickupEmpty func(j int) bool) string {
	if stepPayload != "" {
		return stepPayload
	}
	for j := i - 1; j >= 0; j-- {
		if isPickup(j) {
			if pickupEmpty(j) {
				return ""
			}
			break
		}
	}
	return orderPayload
}

// BinTypeBeforeStep names the carrier the nearest PICKUP ahead of index i is
// holding — the one a dropoff at i is about to put down.
//
// Backwards from i rather than tracked in a variable, because this runs on the
// REPLAY path, where only the steps still naming a group are re-resolved and the
// walk therefore skips most of the list. A carried variable would be updated on
// the iterations that happen to re-resolve and stale on the ones that do not.
// The lists are a handful of steps long, so the scan costs nothing.
func (p *Planner) BinTypeBeforeStep(steps []Step, i int) *int64 {
	return p.binTypeBeforeStepOver(p.db, steps, i)
}

// binTypeBeforeStepOver is BinTypeBeforeStep with the pickup's node read through
// r: the store, or the replay walk's one read of its steps (walkNodes).
func (p *Planner) binTypeBeforeStepOver(r stepReader, steps []Step, i int) *int64 {
	if cart := p.cartBeforeStepOver(r, steps, i); cart != nil {
		id := cart.BinTypeID
		return &id
	}
	return nil
}

// CartBeforeStep is BinTypeBeforeStep's cart: the one bin standing where the
// nearest pickup ahead of index i lifts, nil when that is not exactly one bin.
func (p *Planner) CartBeforeStep(steps []Step, i int) *bins.Bin {
	return p.cartBeforeStepOver(p.db, steps, i)
}

// cartBeforeStepOver is CartBeforeStep with the pickup's node read through r
// (BinAtNode's two reads, once).
func (p *Planner) cartBeforeStepOver(r stepReader, steps []Step, i int) *bins.Bin {
	defer observe(p.db, "bin-type-before-step")()
	for j := i - 1; j >= 0; j-- {
		if steps[j].Action != protocol.ActionPickup || steps[j].Node == "" {
			continue
		}
		return BinAtNode(r, steps[j].Node)
	}
	return nil
}

// cartStatement is what a dropoff puts down, as the store resolution is told
// it: the cart's type when its lift is pinned to exactly one bin, and the part
// that cart carries (binresolver.BinTypeStatement.ForPart), which the group
// pick reads against a member's part pin; untyped, with no part, otherwise.
// An empty, the cart's own or one the drop's payload says it puts down
// (dropPayload "", DropPayload's answer after an Empty pickup), belongs to its
// order's part (orderPart, ForEmptyOf), whose home is its own.
func cartStatement(cart *bins.Bin, orderPart, dropPayload string) binresolver.BinTypeStatement {
	if cart == nil {
		st := binresolver.UnknownBinType("complex step: no preceding pickup resolved to exactly one carrier")
		if dropPayload == "" {
			st = st.ForEmptyOf(orderPart)
		}
		return st
	}
	st := binresolver.KnownBinType(cart.BinTypeID).ForPart(cart.PayloadCode)
	if cart.PayloadCode == "" {
		st = st.ForEmptyOf(orderPart)
	}
	return st
}

// BinAtNode is the one carrier standing on nodeName: the cart a just-resolved
// pickup lifts, so the dropoff that follows can be fenced by its type at intake
// and its part read against a group's pins (cartStatement). Exactly one, or
// nothing, the rule typeFromDestinationPosition uses: zero means the pickup
// resolved against something this read cannot see (a lane's slot rows, a group
// child picked for a bin not yet placed), and many is a guess; both resolve the
// dropoff untyped. Every error returns nil: a narrowing that cannot be computed
// does not refuse an order. Two reads: the node, and what stands on it.
func BinAtNode(db stepReader, nodeName string) *bins.Bin {
	defer observe(db, "bin-type-at-node")()
	if nodeName == "" {
		return nil
	}
	node, err := db.GetNodeByDotName(nodeName)
	if err != nil || node == nil {
		return nil
	}
	binsAt, err := db.ListBinsByNode(node.ID)
	if err != nil || len(binsAt) != 1 {
		return nil
	}
	return binsAt[0]
}

// StepNode resolves a single step's node: a node group through the group
// resolver, a concrete node as it stands, and no node through the shared
// finder's plant-wide fallback by payload code. Every source-finding path here
// routes through the shared finder (dispatch.SourceFinder's picker); a buried
// answer is dispatched blind, as the fallback below says.
//
// leg is who asks and where this step's carrier goes: the order's Asker,
// ProcessNode and PayloadCode (the part an empty it sets down belongs to), and
// the step's SetDownNode (its next dropoff). No other field of it is read.
func (p *Planner) StepNode(step protocol.ComplexOrderStep, orderPayload string,
	leg Need, cart *bins.Bin) (string, string, error) {
	return p.stepNodeOver(p.db, step, orderPayload, leg, cart)
}

// stepNodeOver is StepNode with the step's node read through r: the store, or
// the replay walk's one read of its steps (walkNodes).
func (p *Planner) stepNodeOver(r stepReader, step protocol.ComplexOrderStep, orderPayload string,
	leg Need, cart *bins.Bin) (string, string, error) {
	defer observe(p.db, "step-node")()
	asker := leg.Asker
	payloadCode := StepPayload(step, orderPayload)
	// A pickup that names its bin goes to wherever that bin stands: the
	// operator chose it (a held partial to finish), so no other is sought.
	if step.Action == protocol.ActionPickup && step.BinID != 0 && p.finder != nil {
		b, err := p.finder.db.GetBin(step.BinID)
		if err != nil || b == nil || b.NodeName == "" {
			return "", "", fmt.Errorf("the bin the pickup names (%d) is not standing anywhere", step.BinID)
		}
		return b.NodeName, "", nil
	}
	if step.Node != "" {
		node, err := r.GetNodeByDotName(step.Node)
		if err != nil {
			return "", "", fmt.Errorf("node %q not found", step.Node)
		}
		return p.stepNodeAt(node, step, orderPayload, leg, cart)
	}
	// Global fallback: when Edge sends no node, resolve the pickup SOURCE using
	// the payload code (FindSourceBinFIFO / FindEmptyCompatibleBin). Blank
	// dropoffs are deferred and short-circuited by the callers, so they never
	// reach here — there is no dropoff fallback.
	if payloadCode != "" {
		switch step.Action {
		case protocol.ActionPickup:
			// No order-level destination here (this picks the source), so no
			// node to exclude: a need with no source node and NodeLocal false
			// skips tiers 1-4 and lands on the tier-5 plant-wide finders, an
			// empty carrier for an Empty leg, else a full (FIFO).
			intent := IntentFull
			if step.Empty {
				intent = IntentEmpty
			}
			res := p.finder.Pick(Need{
				PayloadCode: payloadCode,
				Intent:      intent,
				Asker:       asker,
				ProcessNode: leg.ProcessNode,
				SetDownNode: leg.SetDownNode,
			})
			switch res.Outcome {
			case OutcomeFound:
				p.debug("resolveStepNode: global fallback pickup → %s (bin %d)", res.Node.Name, res.Bin.ID)
				return res.Node.Name, "", nil
			case OutcomeReshuffle:
				// A buried answer is dispatched blind, as in stepNodeAt's NGRP branch.
				return res.Buried.Slot.Name, "", nil
			default:
				if step.Empty {
					return "", "", fmt.Errorf("no empty carrier for payload %q", payloadCode)
				}
				return "", "", fmt.Errorf("no source bin for payload %q", payloadCode)
			}
		}
	}
	return "", "", fmt.Errorf("step requires either node or payload_code for resolution")
}

// stepNodeAt is StepNode for a step whose node has been read (node is
// step.Node's row): a node group resolved to one of its slots by the step's own
// rules, a concrete node as it stands.
func (p *Planner) stepNodeAt(node *nodes.Node, step protocol.ComplexOrderStep, orderPayload string,
	leg Need, cart *bins.Bin) (string, string, error) {
	asker := leg.Asker
	payloadCode := StepPayload(step, orderPayload)
	// A pickup or a wait naming a lane is refused by name: a lane is its slots,
	// and its own node never holds a bin, so the order would sit for ever. The
	// Edge's save refuses a lane in every role; its complex-order API and a
	// hand-posted request do not. A set-down naming a lane is not this rule's.
	// PIN: TestComplexIntake_RefusesAPickupOrWaitNamingALane (dispatch)
	if node.IsSynthetic && node.NodeTypeCode == protocol.NodeClassLANE {
		switch step.Action {
		case protocol.ActionPickup:
			return "", "", fmt.Errorf("%s: %q", protocol.MsgLaneIsNotASource, step.Node)
		case protocol.ActionWait:
			return "", "", fmt.Errorf("%s: %q", protocol.MsgLaneIsNotAStagingNode, step.Node)
		}
	}
	// Auto-detect group nodes and resolve to a concrete slot.
	if p.resolvesGroup(node) {
		// An Empty pickup leg ("bring an empty to fill") resolves to a slot
		// holding an empty compatible carrier, not a payload-matching full, as
		// the finder's group-scoped empty tier does (step.Empty carries it).
		if step.Action == protocol.ActionPickup && step.Empty {
			// Through the shared finder (tier 3, FindEmptyCompatibleBinInGroup,
			// excludeID 0 because the need carries no DeliveryNode).
			res := p.finder.Pick(Need{
				SourceNode:  step.Node,
				PayloadCode: payloadCode,
				ProcessNode: leg.ProcessNode,
				SetDownNode: leg.SetDownNode,
				Intent:      IntentEmpty,
				Asker:       asker,
			})
			switch res.Outcome {
			case OutcomeFound:
				return res.Node.Name, step.Node, nil
			case OutcomeReshuffle:
				// A pickup a wait is held under digs first: the robot would be sent
				// to stand under an empty it cannot reach, so the order takes the
				// dig before it goes, as a full's burial does through the resolver.
				// PIN: TestDispatcher_ComplexOrder_AWaitInALaneDigsItsBinOutFirst (dispatch)
				if leg.underWait {
					return "", "", fmt.Errorf("the empty carrier in group %s is buried: %w", step.Node, res.Buried)
				}
				// Any other buried empty is dispatched blind: the slot is not checked
				// for access here, and in a marked lane the gate holds such a pickup
				// at the group's waiting spot, under lane-target-buried.
				return res.Buried.Slot.Name, step.Node, nil
			default:
				// The empty its own dig exposed: the group's empty finders are
				// owner-blind (BinUnheldSQL) and the dig reserved the bin for this
				// order, so a pickup a wait is held under takes the empty it holds
				// in this group, as a full's owner-aware resolver would.
				if leg.underWait {
					if slot := p.ownHeldEmptyIn(node, asker.OrderID); slot != "" {
						return slot, step.Node, nil
					}
				}
				// Wait and Structural both answer the resolution error below; a DB
				// error and no bin read alike, as the finder folds both into Wait.
				return "", "", fmt.Errorf("no empty carrier in group %s", step.Node)
			}
		}
		// Per STEP, not per order: one complex order's steps go both ways,
		// which is why the resolver takes a direction rather than the
		// order's type.
		mode := binresolver.ResolveModeRetrieve
		if step.Action == protocol.ActionDropoff {
			mode = binresolver.ResolveModeStore
		}
		// The carrier type, for the dropoff that has one: at intake the order row
		// does not exist, so the resolver cannot derive it, and the destination
		// is then locked in (reResolveComplexStepsFor re-resolves only steps
		// still naming a group). The preceding pickup's one cart is the answer
		// (cartStatement); none resolves untyped.
		storeCarrier := binresolver.NoBinType
		if mode == binresolver.ResolveModeStore {
			storeCarrier = cartStatement(cart, leg.PayloadCode, payloadCode)
			// A drop into a group is chosen by the one chooser (ChooseDrop), at
			// intake and at acquiring alike. Its own later pickups are set
			// aside once every step has its slot (unwallOwnPickups).
			choice, err := p.ChooseDrop(node, DropNeed{Payload: payloadCode, Stated: storeCarrier, Asker: asker,
				Trade: leg.trade})
			if err != nil {
				return "", "", fmt.Errorf("cannot resolve group %s: %w", step.Node, err)
			}
			return choice.Slot.Name, step.Node, nil
		}
		result, err := p.resolver.Resolve(node, mode, payloadCode, storeCarrier, asker, nil)
		if err != nil {
			return "", "", fmt.Errorf("cannot resolve group %s: %w", step.Node, err)
		}
		return result.Node.Name, step.Node, nil
	}
	// A concrete source for an empty: a partial of the part to finish, in
	// its home or standing here, comes first (Finder.PartialToFinish), as it
	// does at a group source (tier 2b).
	// Not at a line position: a press's deck pickup is the index move of the
	// deck's own carrier, not a refill to finish a partial with.
	if step.Action == protocol.ActionPickup && step.Empty && payloadCode != "" && p.finder != nil &&
		!p.finder.isLinePosition(node.Name) {
		if pb := p.finder.PartialToFinish(payloadCode, node.Name, 0, asker); pb != nil && pb.NodeName != "" {
			return pb.NodeName, "", nil
		}
	}
	return node.Name, "", nil
}

// NextDropoffNode names where the carrier a leg is picking up is going: the
// first dropoff at or after this step that names a node, since that is where
// the carrier is set down next. It is outflow typing's input: an empty pull has
// no payload to reason from, so the finder reads what fits at this position
// (typeFromDestinationPosition), and a plant with no per-position types
// narrows nothing. It is not the strict fence's input, which is who the leg is
// for (Need.ProcessNode): an index refill sets its empty down on the paired
// node for the press, and a fence keyed on it would shut the press out.
// PIN: TestStrictGroup_ComplexLegToThePairedNodeIsNotFencedForItsSupportedPress (engine)
func NextDropoffNode(steps []protocol.ComplexOrderStep, from int) string {
	for i := from; i < len(steps); i++ {
		if steps[i].Action == protocol.ActionDropoff && steps[i].Node != "" {
			return steps[i].Node
		}
	}
	return ""
}

// NextDropoffStep is NextDropoffNode over a resolved step list: where a
// pickup's carrier is set down next, for the replay and the allocator.
func NextDropoffStep(steps []Step, from int) string {
	for i := from; i < len(steps); i++ {
		if steps[i].Action == protocol.ActionDropoff && steps[i].Node != "" {
			return steps[i].Node
		}
	}
	return ""
}
