package plan

import (
	"fmt"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// vacated.go: a drop may land on the slot a committed lift vacates. Every site
// that asks whether a node will be clear when a leg's set-down reaches it, a
// lift emptying it first, asks ClearAtStep, whose Credit says why (CreditBy).
// The rule, what each asker takes, the stamp and why it validates itself are
// docs/order-lifecycle.md, "A drop onto the slot a committed lift vacates".
// The planner decides and writes nothing: the dispatcher stamps the plan, logs
// the grant and asks its own in-flight question, and Core holds the release
// (dispatch/vacate_hold.go).
// PIN: TestClearAtStep_TheOneCredit
// PIN: TestVacatedSlot_P1_IncidentReturnLandsOnTheBufferTheSupplyEmpties (dispatch)

// Vacate is the vacate stamp on a dropoff, declared once in protocol with the
// wait kinds (protocol.VacateStamp, which carries its field notes).
type Vacate = protocol.VacateStamp

// VacateKindSibling marks the stamp on a grant's sibling (protocol.VacateKindSibling).
const VacateKindSibling = protocol.VacateKindSibling

// SameGrant reports whether two stamps record the same grant — node, bin,
// partner and kind — whenever they were written.
func SameGrant(a, b *Vacate) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Node == b.Node && a.Bin == b.Bin && a.Partner == b.Partner && a.Kind == b.Kind
}

// PairLeg is a leg's swap sibling as the planner reads it: the sibling order and
// its plan. When the pass that formed the pair hands it over, Steps are its
// THIS-PASS resolved steps and Lifts the pickups it claimed; read from the store,
// Steps are its stored plan and Lifts is nil.
type PairLeg struct {
	Partner int64
	Steps   []Step
	Lifts   []Lift
}

// Sibling is a leg's swap sibling as the dispatcher hands it to the planner
// (Need.Sibling): the pass's partner when it is in this pass, which costs
// nothing to read, else the stored row, read once on the first ask (Leg) and
// kept. A nil *Sibling is no sibling.
type Sibling struct {
	pass *PairLeg
	read func() *PairLeg
	done bool
	leg  *PairLeg
}

// NewSibling is the sibling from the pass (pass, nil when the pass handed none)
// or, failing that, from read (nil when it cannot be read or is terminal).
func NewSibling(pass *PairLeg, read func() *PairLeg) *Sibling {
	return &Sibling{pass: pass, read: read}
}

// InPass is the sibling when the pass handed it over, else nil. It never reads.
func (s *Sibling) InPass() *PairLeg {
	if s == nil {
		return nil
	}
	return s.pass
}

// Leg is the sibling: the pass's, else the stored one, read on the first ask.
func (s *Sibling) Leg() *PairLeg {
	if s == nil {
		return nil
	}
	if s.pass != nil {
		return s.pass
	}
	if !s.done {
		s.done = true
		if s.read != nil {
			s.leg = s.read()
		}
	}
	return s.leg
}

// Lift is one pickup the partner claimed this pass: the bin, where it stands,
// and the step of the partner's plan that lifts it.
type Lift struct {
	Bin  int64
	Node string
	Step int
}

// StampHonoured returns the step's stamp when it still speaks for the node the
// step drops at, else nil. Every reader goes through this.
func StampHonoured(s Step) *Vacate {
	if s.Action != protocol.ActionDropoff || s.Vacate == nil || s.Vacate.Node == "" || s.Vacate.Node != s.Node {
		return nil
	}
	return s.Vacate
}

// PartnerStamp is StampHonoured narrowed to a (b) grant — the stamp the slot
// claim's partner arm credits. A sibling stamp is not a grant and is not
// returned.
func PartnerStamp(s Step) *Vacate {
	if st := StampHonoured(s); st != nil && st.Partner != 0 && st.Kind == "" {
		return st
	}
	return nil
}

// FenceStamp is StampHonoured narrowed to a stamp a release must keep: another
// order's lift empties the node (a (b) grant or a sibling stamp).
func FenceStamp(s Step) *Vacate {
	if st := StampHonoured(s); st != nil && st.Partner != 0 {
		return st
	}
	return nil
}

// ── THE TWO BOUNDARY PREDICATES ─────────────────────────────────────────────
//
// Deliberately not widen's predicate. Widen asks which pickups should see today's
// pools; these ask what is physically committed.

// SplitAtWait is the prefix of a plan the fleet create sends: everything before
// the plan's first wait, and the wait itself when it names a node (it becomes a
// Wait block). hasWait reports whether there is one.
func SplitAtWait(steps []Step) (preWait []Step, hasWait bool) {
	for i, s := range steps {
		if s.Action == protocol.ActionWait {
			if s.Node != "" {
				// Wait-with-node: include it (becomes a Wait block), split after.
				return steps[:i+1], true
			}
			// Bare wait: split before (no block for this step).
			return steps[:i], true
		}
	}
	return steps, false
}

// CommittedAtDispatch reports whether the pickup at step i is sent to the fleet
// by the dispatch itself: it sits in the SplitAtWait prefix — before the plan's
// first wait of ANY kind, which is what the create sends — and no step at or
// before it touches a lane node, since the splice can put a gate wait in front
// of a lane entry at fleet create and delay the lift behind it. isLaneNode nil
// skips the lane test, for callers that only rank legs.
func CommittedAtDispatch(steps []Step, i int, isLaneNode func(string) bool) bool {
	if i < 0 || i >= len(steps) || steps[i].Action != protocol.ActionPickup || steps[i].Node == "" {
		return false
	}
	pre, _ := SplitAtWait(steps)
	if i >= len(pre) {
		return false
	}
	if isLaneNode == nil {
		return true
	}
	for j := 0; j <= i; j++ {
		if steps[j].Action != protocol.ActionWait && steps[j].Node != "" && isLaneNode(steps[j].Node) {
			return false
		}
	}
	return true
}

// HeldForRelease reports whether the drop at step i waits for a station release:
// a station-owned wait comes before it. A leg with none is not a (b) dropper,
// because nothing stands between its dispatch and its drop for the release
// fence to hold. protocol.IsStationWaitKind counts an untagged wait as the
// station's during the drain window; when that arm goes, so does this answer
// for untagged plans. PIN: TestHeldForRelease_UntaggedWait (dispatch)
func HeldForRelease(steps []Step, i int) bool {
	if i > len(steps) {
		i = len(steps)
	}
	for j := 0; j < i; j++ {
		if steps[j].Action == protocol.ActionWait && protocol.IsStationWaitKind(steps[j].WaitKind) {
			return true
		}
	}
	return false
}

// LiftsBeforeFirstWait is the stage-1 ranking key: a leg with a pickup the
// dispatch commits runs first, so the leg after it can be handed that fact. It
// reads the persisted plan and asks no lane question — ranking a leg first grants
// nothing, and the grant asks the full CommittedAtDispatch.
func LiftsBeforeFirstWait(steps []Step) bool {
	for i := range steps {
		if CommittedAtDispatch(steps, i, nil) {
			return true
		}
	}
	return false
}

// ── THE SLOT BOOK ───────────────────────────────────────────────────────────

// SlotBookDB is the slot book's read surface: what stands on a node and who
// holds it, and what an order holds.
type SlotBookDB interface {
	GetNodeByDotName(name string) (*nodes.Node, error)
	ListBinsByNode(nodeID int64) ([]*bins.Bin, error)
	BinsReservedByOrder(orderID int64) ([]int64, error)
}

// BinsAtStep is the first read of the slot book: what a plan finds on a node
// when it reaches step `at`, the bins there now less those this plan's earlier
// pickups there take (taken; remaining is what is left, and a dropoff at `at`
// finds the node clear exactly when remaining is empty). An earlier pickup
// takes the bin this order holds there, else one nobody holds; a bin another
// order holds stays, and a pickup that re-collects a carrier this plan set down
// there takes that carrier. Four checks ask it, so one plan is clear or blocked
// alike at each (a keep-staged combined supply lifts the kept bin off inbound
// staging, stages its own carrier there and collects it later):
//
//   - the destination gate (reserveComplexDestination) asks it of a declared
//     exclusive dropoff, before anything is reserved, through ClearAtStep;
//   - the relay rule (reserveComplexPlan) asks it of a re-collect;
//   - the slot claim (the complex hand, handFromComplexPlan) asks it of
//     the staging slot it is about to take, and ConfirmSlotClaim re-checks the
//     answer inside the claim;
//   - the one credit (ClearAtStep) asks it of every set-down it is asked
//     about, for its Own and Empty answers; the sibling's bin is credited
//     separately (siblingClears).
func BinsAtStep(db SlotBookDB, orderID int64, steps []Step, at int, node string) (
	remaining []*bins.Bin, taken []int64, err error) {
	return BinsAtStepOver(db, db, orderID, steps, at, node)
}

// BinsAtStepOver is BinsAtStep with the node read by name through byName: the
// store, or a complex attempt's one read of its plan (dispatch's attemptNodes,
// which answers as the store does). What stands on the node and what the order
// holds are the store's reads.
// PIN: TestAttemptNodes_AnswerAsTheStoreDoes (dispatch)
func BinsAtStepOver(db SlotBookDB, byName NodeByName, orderID int64, steps []Step, at int, node string) (
	remaining []*bins.Bin, taken []int64, err error) {
	if node == "" {
		return nil, nil, nil
	}
	n, err := byName.GetNodeByDotName(node)
	if err != nil || n == nil {
		return nil, nil, nil // an unresolvable node holds nothing anyone can count
	}
	onNode, err := db.ListBinsByNode(n.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("list bins at %s: %w", node, err)
	}
	if len(onNode) == 0 {
		return nil, nil, nil
	}
	reserved, err := db.BinsReservedByOrder(orderID)
	if err != nil {
		return nil, nil, fmt.Errorf("list reservations for order %d: %w", orderID, err)
	}
	ours := make(map[int64]bool, len(reserved))
	for _, id := range reserved {
		ours[id] = true
	}
	for _, b := range onNode {
		if b.ClaimedBy != nil && *b.ClaimedBy == orderID {
			ours[b.ID] = true
		}
	}

	if at > len(steps) {
		at = len(steps)
	}
	takenSet := make(map[int64]bool)
	carried := 0 // carriers this plan has set down at the node and not yet re-collected
	for _, s := range steps[:at] {
		if s.Node != node {
			continue
		}
		switch s.Action {
		case protocol.ActionDropoff:
			carried++
		case protocol.ActionPickup:
			if carried > 0 {
				carried--
				continue
			}
			if b := takenByPickup(onNode, takenSet, ours); b != nil {
				takenSet[b.ID] = true
			}
		}
	}
	for _, b := range onNode {
		if takenSet[b.ID] {
			taken = append(taken, b.ID)
		} else {
			remaining = append(remaining, b)
		}
	}
	return remaining, taken, nil
}

// takenByPickup is the bin one earlier pickup takes off the node: one this order
// holds, else one nobody holds. nil when every bin left there is somebody else's.
func takenByPickup(onNode []*bins.Bin, taken, ours map[int64]bool) *bins.Bin {
	for _, b := range onNode {
		if !taken[b.ID] && ours[b.ID] {
			return b
		}
	}
	for _, b := range onNode {
		if !taken[b.ID] && b.ClaimedBy == nil && !b.HasPendingReservation && !b.Locked {
			return b
		}
	}
	return nil
}

// ── THE RULE ────────────────────────────────────────────────────────────────

// IsLaneNode reports whether a node is a lane or a lane slot. Unreadable counts
// as a lane: the answer can only refuse a grant, and refusing is a wait.
func (p *Planner) IsLaneNode(name string) bool {
	n, err := p.db.GetNodeByDotName(name)
	if err != nil || n == nil {
		return true
	}
	return p.nodeIsLaneOrLaneSlot(n)
}

func (p *Planner) nodeIsLaneOrLaneSlot(n *nodes.Node) bool {
	if n.NodeTypeCode == protocol.NodeClassLANE {
		return true
	}
	if n.ParentID == nil {
		return false
	}
	parent, err := p.db.GetNode(*n.ParentID)
	if err != nil || parent == nil {
		return true
	}
	return parent.NodeTypeCode == protocol.NodeClassLANE
}

// CreditBy says why ClearAtStep found a set-down's node clear
// (docs/order-lifecycle.md, "A drop onto the slot a committed lift vacates").
type CreditBy int

const (
	// CreditNone is not clear.
	CreditNone CreditBy = iota
	// CreditEmpty: nothing stands on the node at the step.
	CreditEmpty
	// CreditOwn: the leg's own earlier pickups there take every bin.
	CreditOwn
	// CreditSent (b1): the sibling's lift of the one bin is sent at dispatch.
	CreditSent
	// CreditStanding (b2): the sibling waits standing on the node, then lifts
	// the one bin.
	CreditStanding
)

// Credit is ClearAtStep's answer for one set-down.
type Credit struct {
	Clear bool
	By    CreditBy
	// Partner is the sibling whose lift clears the node, and Bin the one bin it
	// lifts (Sent and Standing).
	Partner int64
	Bin     int64
	// Taken is the bins the leg's own earlier pickups there take: the slot
	// claim's takenFirst. Set whatever the answer.
	Taken []int64
	// InPass: the sibling ran earlier in this pass and claimed Bin at the lift.
	// Held: the sibling holds Bin (its claim, or its pending reservation with no
	// claim); false is a bin nobody holds. Release: the set-down waits for a
	// station release (HeldForRelease). What the askers that stamp read
	// (StampOf).
	InPass  bool
	Held    bool
	Release bool
}

// ClearAtStep is the one answer to whether node will be clear when set-down i
// of need.Order's plan reaches it (the rule: docs/order-lifecycle.md, "A drop
// onto the slot a committed lift vacates"). need.Sibling is the
// leg's swap sibling, read only when one bin stands to be credited.
func (p *Planner) ClearAtStep(need Need, steps []Step, i int, node string) Credit {
	return p.ClearAtStepOver(p.db, need, steps, i, node)
}

// ClearAtStepOver is ClearAtStep with the node read by name through byName: the
// store, or a complex attempt's one read of its plan (dispatch's attemptNodes),
// as BinsAtStepOver reads it.
func (p *Planner) ClearAtStepOver(byName NodeByName, need Need, steps []Step, i int, node string) Credit {
	defer observe(p.db, "clear-at-step")()
	if need.Order == 0 || node == "" || i < 0 || i >= len(steps) || steps[i].Action != protocol.ActionDropoff {
		return Credit{}
	}
	n, err := byName.GetNodeByDotName(node)
	if err != nil || n == nil || n.IsSynthetic || p.nodeIsLaneOrLaneSlot(n) {
		return Credit{}
	}
	remaining, taken, err := BinsAtStepOver(p.db, byName, need.Order, steps, i, node)
	if err != nil {
		return Credit{}
	}
	switch {
	case len(remaining) == 0 && len(taken) == 0:
		return Credit{Clear: true, By: CreditEmpty}
	case len(remaining) == 0:
		return Credit{Clear: true, By: CreditOwn, Taken: taken}
	case len(remaining) > 1 || len(taken) > 0:
		return Credit{Taken: taken} // one lift empties one bin, never two
	}
	// The lane test of the sibling's committed lift asks about node again; it was
	// answered above, so it is not read twice.
	isLane := func(name string) bool { return name != node && p.IsLaneNode(name) }
	return p.siblingClears(need, steps, i, node, remaining[0], isLane)
}

// siblingClears is the rule for the one bin b left on node at set-down i: the
// sibling's lift of it, Sent or Standing, or not clear. isLane is the lane test
// CommittedAtDispatch asks of the steps up to the sibling's lift.
func (p *Planner) siblingClears(need Need, steps []Step, i int, node string, b *bins.Bin,
	isLane func(string) bool) Credit {
	sib := need.Sibling.Leg()
	if sib == nil || sib.Partner == 0 {
		return Credit{}
	}
	c := Credit{Partner: sib.Partner, Bin: b.ID, Release: HeldForRelease(steps, i)}
	switch {
	case b.ClaimedBy != nil:
		if *b.ClaimedBy != sib.Partner {
			return Credit{} // another order's bin is not the one the sibling lifts
		}
		c.Held = true
	case b.HasPendingReservation:
		if b.PendingReservedBy == nil || *b.PendingReservedBy != sib.Partner {
			return Credit{}
		}
		c.Held = true
	case b.Locked:
		return Credit{}
	}
	k := lastTouchAt(sib.Steps, node)
	if k < 0 || sib.Steps[k].Action != protocol.ActionPickup || !PartnerLiftsResident(sib.Steps, k, node) {
		return Credit{}
	}
	// Standing first: a pickup behind a wait is not sent at dispatch, and this
	// test reads nothing, where CommittedAtDispatch's lane test reads nodes.
	if standsAt(sib.Steps, k, node) {
		c.Clear, c.By = true, CreditStanding
		return c
	}
	if !CommittedAtDispatch(sib.Steps, k, isLane) {
		return Credit{}
	}
	if need.Sibling.InPass() != nil {
		for _, l := range sib.Lifts {
			if l.Bin == b.ID && l.Node == node && l.Step == k {
				c.InPass = true
			}
		}
		if !c.InPass {
			return Credit{} // the pass's sibling did not claim this bin at that lift
		}
	}
	c.Clear, c.By = true, CreditSent
	return c
}

// lastTouchAt is the index of the last pickup or dropoff of steps at node, or -1.
func lastTouchAt(steps []Step, node string) int {
	for k := len(steps) - 1; k >= 0; k-- {
		if steps[k].Node == node && (steps[k].Action == protocol.ActionPickup || steps[k].Action == protocol.ActionDropoff) {
			return k
		}
	}
	return -1
}

// standsAt reports whether the pickup at step k follows a wait at node with no
// other node visited between: the robot waits standing on the node it lifts
// from.
func standsAt(steps []Step, k int, node string) bool {
	for j := k - 1; j >= 0; j-- {
		if steps[j].Action == protocol.ActionWait {
			return steps[j].Node == node
		}
		if steps[j].Node != "" && steps[j].Node != node {
			return false
		}
	}
	return false
}

// Grants reports whether a credit lets a set-down go at an asker that re-points
// a drop or passes a gate on it (the park's vacated arm, both gates, the group
// arm): an own lift of the one bin, or a Sent (b1) lift by a sibling that ran
// earlier in this pass, holds the bin, and whose set-down waits for a station
// release, so Core can hold that release until the fleet reports the lift
// (dispatch/vacate_hold.go). A sibling read from the store is credited at the
// park's own spot alone. A Standing credit is not a grant: it goes unstamped,
// through the gates' and the spot's own arms.
func (c Credit) Grants() bool {
	switch c.By {
	case CreditOwn:
		return len(c.Taken) == 1
	case CreditSent:
		return c.InPass && c.Held && c.Release
	}
	return false
}

// StampOf is the vacate stamp a credit writes on the set-down at node, or nil:
//   - Sent (b1): at every spot that credits it, from the pass or the store,
//     when the sibling holds the bin and Core can hold the set-down's release:
//     a safety net that holds the set-down until the fleet confirms the lift
//     (vacate_hold.go).
//   - Own: only on a fungible drop (resolved from a group), whose one reader is
//     the final-drop gate's re-ask before it reverts the drop to its group; a
//     named drop is re-asked anyway.
//   - Standing (b2): none. Its sibling waits standing on the node, so the fleet
//     sequences the two robots, and a stamp would hold this release while arm Y
//     holds the sibling's and wedge the pair
//     (TestVacate_AStampAtTheHome_HoldsOnlyWhatItShould).
func StampOf(node string, fungible bool, c Credit) *Vacate {
	switch c.By {
	case CreditSent:
		if c.Held && c.Release {
			return &Vacate{Node: node, Bin: c.Bin, Partner: c.Partner}
		}
	case CreditOwn:
		if fungible && len(c.Taken) == 1 {
			return &Vacate{Node: node, Bin: c.Taken[0]}
		}
	}
	return nil
}

// PartnerLiftsResident reports whether the partner's pickup at step k takes a bin
// that was on node before the partner arrived, rather than re-collecting a
// carrier the partner itself set down there earlier — BinsAtStep's carried
// logic, walked over the partner's plan. A re-collect vacates nothing.
func PartnerLiftsResident(steps []Step, k int, node string) bool {
	if k < 0 || k >= len(steps) || steps[k].Node != node || steps[k].Action != protocol.ActionPickup {
		return false
	}
	carried := 0
	for j := 0; j < k; j++ {
		if steps[j].Node != node {
			continue
		}
		switch steps[j].Action {
		case protocol.ActionDropoff:
			carried++
		case protocol.ActionPickup:
			if carried > 0 {
				carried--
			}
		}
	}
	return carried == 0
}

// VacatedGroupChild is the NGRP store arm, the group pick's fourth rung: a drop
// into a group with no free child, asked of the children a committed lift is
// emptying (this leg's own earlier pickups, the pass's sibling's claimed ones,
// the sibling's last pickups in its plan), taking a child where ClearAtStep's
// credit Grants and stamps (StampOf), or where the sibling waits standing on it
// and lifts its bin (b2, unstamped; the caller hands the credit to the hand's
// slot claim), and not a child another set-down of the plan targets
// (setsDownElsewhere). The rest of the slot is asked through the resolver's own
// fences (binresolver.ResolveStoreVacated). First admitted child wins: its
// name, the stamp (nil for b2) and the credit; "" means capacity stands.
func (p *Planner) VacatedGroupChild(need Need, steps []Step, i int, group *nodes.Node) (string, *Vacate, Credit) {
	defer observe(p.db, "vacated-group")()
	var candidates []string
	seen := map[string]bool{}
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			candidates = append(candidates, n)
		}
	}
	for j := 0; j < i; j++ {
		if steps[j].Action == protocol.ActionPickup {
			add(steps[j].Node)
		}
	}
	if pass := need.Sibling.InPass(); pass != nil {
		for _, l := range pass.Lifts {
			add(l.Node)
		}
	}
	if sib := need.Sibling.Leg(); sib != nil {
		for k, s := range sib.Steps {
			if s.Action == protocol.ActionPickup && lastTouchAt(sib.Steps, s.Node) == k {
				add(s.Node)
			}
		}
	}
	gr := &binresolver.GroupResolver{DB: p.db, DebugLog: p.dbg}
	for _, name := range candidates {
		if setsDownElsewhere(steps, i, name) {
			continue // another set-down of this plan holds that slot
		}
		n, err := p.db.GetNodeByDotName(name)
		if err != nil || n == nil || n.ParentID == nil || *n.ParentID != group.ID {
			continue
		}
		credit := p.ClearAtStep(need, steps, i, name)
		var st *Vacate
		vacating := []int64{credit.Bin}
		switch {
		case credit.Grants():
			if st = StampOf(name, true, credit); st == nil { // a child the group resolves is fungible
				continue
			}
			vacating = []int64{st.Bin}
		case credit.By == CreditStanding:
		default:
			continue
		}
		payload := ResolvedStepPayload(steps[i], need.PayloadCode)
		carrier := cartStatement(p.CartBeforeStep(steps, i), need.PayloadCode, payload)
		if _, err := gr.ResolveStoreVacated(group, n, vacating, payload, carrier, need.Asker); err != nil {
			p.debug("vacated: order %d step %d: %s refused by the group's fences: %v", need.Order, i, name, err)
			continue
		}
		return name, st, credit
	}
	return "", nil, Credit{}
}
