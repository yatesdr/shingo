package dispatch

import (
	"encoding/json"
	"log"
	"sort"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch/plan"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// vacated_slot.go — the dispatcher's half of the vacated-slot rule.
//
// THE RULE IS THE PLANNER'S (dispatch/plan/vacated.go, ClearAtStep): whether a
// set-down's node will be clear when it gets there, because a lift empties it
// first, read through the slot book (plan.BinsAtStep) and decided once. This
// file keeps what is not a decision: the pair's pass (pairPass) and the one
// reader of a leg's sibling (siblingLeg), the stage-1 order, the in-flight half
// each asker asks of its own predicate, the stamp written onto the persisted
// plan with the time it was written, and the INFO line each grant logs. The
// release fence (U5, arms Z and Y) is gone: Core holds a release on the stamp
// until the bin lifts (vacate_hold.go).

// vacateStamp is the planner's grant record (plan.Vacate).
type vacateStamp = plan.Vacate

func partnerStamp(s resolvedStep) *vacateStamp { return plan.PartnerStamp(s) }

// pairPass is what the leg that ran first in stage 1 hands the leg after it:
// its THIS-PASS resolved steps and the bins it claimed. Never re-read from the
// database, and never built for a one-leg slice — a partner already committed or
// faulted is not in this pass. Only a lift the pass hands over is stamped
// (plan.StampOf); a sibling read from the store is credited unstamped by the
// park's spot alone (siblingLeg).
type pairPass struct {
	partner *orders.Order
	steps   []resolvedStep
	claimed []reservedPickup
}

// siblingLeg is a leg's swap sibling, read one way for every asker that credits
// the sibling's lift (plan.Need.Sibling) or plans around it (returnLiftFrom):
// the pass's partner when that partner is this leg's sibling, else the
// sibling's stored row and plan, read on the first ask and kept.
//
// In a pair pass the leg placed second is handed the first (pairPass), and when
// that leg is this one's sibling its row and plan are what two reads would
// return: its phases persisted the plan they resolved (persistWidenedPlan and
// repoint), and a leg that went terminal in them ended the pass before this one
// ran. So the pass answers, and the reads are taken only outside a pass, or
// when the pass holds some other leg.
type siblingLeg struct {
	d     *Dispatcher
	order *orders.Order
	pc    *pairPass
	read  bool
	row   *orders.Order
	steps []resolvedStep
}

func (d *Dispatcher) siblingLeg(order *orders.Order, pc *pairPass) *siblingLeg {
	return &siblingLeg{d: d, order: order, pc: pc}
}

// inPass reports whether the pass's partner is this leg's sibling.
func (s *siblingLeg) inPass() bool {
	return s.pc != nil && s.pc.partner != nil && s.order.SiblingOrderUUID != "" &&
		s.pc.partner.EdgeUUID == s.order.SiblingOrderUUID
}

// get is the sibling's row and plan; ok is false for none or an unreadable one.
func (s *siblingLeg) get() (*orders.Order, []resolvedStep, bool) {
	if s.inPass() {
		return s.pc.partner, s.pc.steps, true
	}
	if !s.read {
		s.read = true
		s.row, s.steps = s.d.storedSibling(s.order)
	}
	return s.row, s.steps, s.row != nil
}

// storedSibling reads the sibling's row and plan from the store, or nil.
func (d *Dispatcher) storedSibling(order *orders.Order) (*orders.Order, []resolvedStep) {
	sibUUID, err := d.db.OrderSiblingUUID(order.ID)
	if err != nil || sibUUID == "" {
		return nil, nil
	}
	sib, err := d.db.GetOrderByUUID(sibUUID)
	if err != nil || sib == nil {
		return nil, nil
	}
	steps, ok := decodeSteps(sib.StepsJSON)
	if !ok {
		return nil, nil
	}
	return sib, steps
}

// planned is the sibling as the planner reads it: the pass's partner with the
// pickups it claimed this pass, else the stored one, read when the planner asks
// and nil when terminal (it lifts nothing).
func (s *siblingLeg) planned() *plan.Sibling {
	var pass *plan.PairLeg
	if s.inPass() {
		pass = &plan.PairLeg{Partner: s.pc.partner.ID, Steps: s.pc.steps}
		for _, cb := range s.pc.claimed {
			pass.Lifts = append(pass.Lifts, plan.Lift{Bin: cb.binID, Node: cb.nodeName, Step: cb.stepIndex})
		}
	}
	return plan.NewSibling(pass, func() *plan.PairLeg {
		row, steps, ok := s.get()
		if !ok || protocol.IsTerminal(row.Status) {
			return nil
		}
		return &plan.PairLeg{Partner: row.ID, Steps: steps}
	})
}

// stageOneOrder is the order the pair's legs acquire in, and so the order the
// pair's one hand takes them (acquireHands): lifters first; then, between two
// legs that tie, the leg whose lift clears a gated node its sibling sets down
// on; ties in id order. The leader election is not this — it stays "lowest
// acquiring id".
//
// THE CLEARING LEG FIRST (the b2 credit). A return dropping on a storage node
// its sibling waits standing on is credited the sibling's bin by its slot claim
// (ClaimSlotTx's partner arm), and that arm credits only a bin the sibling has
// claimed in the same transaction, before it. With the return created first
// (the lower id) the slot claim came first and was refused every pass (lane
// m-partner7, probe-npass-reverse-*.log; TestLoaderPark_AGroupedHomeTradeLeaves).
// A gated node is a storage dropoff (isStorage, the gates' own question) or a
// set-down declared exclusive; a line node is neither, so the two robots of a
// 2-Robot swap at a line keep their order. isStorage is asked only when the
// second leg's lift could clear a node the first sets down on.
func stageOneOrder(legs []*orders.Order, isStorage func(string) bool) []*orders.Order {
	out := append([]*orders.Order(nil), legs...)
	lifts := make(map[int64]bool, len(out))
	plans := make(map[int64][]resolvedStep, len(out))
	for _, l := range out {
		if steps, ok := decodeSteps(l.StepsJSON); ok {
			plans[l.ID] = steps
			lifts[l.ID] = plan.LiftsBeforeFirstWait(steps)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return lifts[out[i].ID] && !lifts[out[j].ID] })
	if len(out) == 2 && lifts[out[0].ID] == lifts[out[1].ID] {
		first, second := plans[out[0].ID], plans[out[1].ID]
		if clearsGatedFor(second, first, isStorage) && !clearsGatedFor(first, second, isStorage) {
			out[0], out[1] = out[1], out[0]
		}
	}
	return out
}

// clearsGatedFor reports whether x's lift clears a gated node y sets down on:
// y drops there (exclusive, or on a storage node), and x's last pickup or drop
// there lifts the bin standing on it (plan.PartnerLiftsResident).
func clearsGatedFor(x, y []resolvedStep, isStorage func(string) bool) bool {
	for _, s := range y {
		if s.Action != protocol.ActionDropoff || s.Node == "" {
			continue
		}
		k := -1
		for j := len(x) - 1; j >= 0; j-- {
			if x[j].Node == s.Node && (x[j].Action == protocol.ActionPickup || x[j].Action == protocol.ActionDropoff) {
				k = j
				break
			}
		}
		if k < 0 || x[k].Action != protocol.ActionPickup || !plan.PartnerLiftsResident(x, k, s.Node) {
			continue
		}
		if s.ExclusiveSlot || isStorage(s.Node) {
			return true
		}
	}
	return false
}

// standingCredit reports whether a step's in-memory credit is the b2 credit:
// the swap sibling waits standing on the node and lifts its bin.
func standingCredit(c *plan.Credit) bool { return c != nil && c.By == plan.CreditStanding }

// creditNeed is the planner's need for a credit asked of this leg: the order,
// and its sibling from the pass or the store (siblingLeg).
func (d *Dispatcher) creditNeed(order *orders.Order, pc *pairPass) plan.Need {
	return plan.Need{PayloadCode: order.PayloadCode, Asker: digAskerFor(order), Order: order.ID,
		Sibling: d.siblingLeg(order, pc).planned()}
}

// clearAtStep asks the planner whether set-down i of order's plan finds node
// clear (plan.Planner.ClearAtStep).
func (d *Dispatcher) clearAtStep(order *orders.Order, steps []resolvedStep, i int, node string, pc *pairPass) plan.Credit {
	return d.pure.ClearAtStep(d.creditNeed(order, pc), steps, i, node)
}

// clearAtStepAt is clearAtStep for a set-down whose node the caller has already
// read (the park's spot), so the credit does not read it again.
func (d *Dispatcher) clearAtStepAt(order *orders.Order, steps []resolvedStep, i int, n *nodes.Node, pc *pairPass) plan.Credit {
	return d.pure.ClearAtStepOver(knownNode{n: n, db: d.db}, d.creditNeed(order, pc), steps, i, n.Name)
}

// knownNode answers a read by name of the one node its caller holds, and asks
// db for any other.
type knownNode struct {
	n  *nodes.Node
	db plan.NodeByName
}

func (k knownNode) GetNodeByDotName(name string) (*nodes.Node, error) {
	if k.n != nil && name == k.n.Name {
		return k.n, nil
	}
	return k.db.GetNodeByDotName(name)
}

// clearAtStepOver is clearAtStep reading the node through a complex attempt's
// read of its plan (attemptNodes).
func (d *Dispatcher) clearAtStepOver(reads nodeReads, order *orders.Order, steps []resolvedStep, i int, node string,
	pc *pairPass) plan.Credit {
	return d.pure.ClearAtStepOver(reads, d.creditNeed(order, pc), steps, i, node)
}

// noOtherInFlight is the in-flight half for the loader and destination-gate
// askers: CheckDropoffCapacity's own predicate — another order delivering to the
// node that holds a claimed bin — with this order excluded. Unreadable refuses.
func (d *Dispatcher) noOtherInFlight(node string, order *orders.Order) bool {
	n, err := d.db.CountInFlightOrdersByDeliveryNodeExcluding(node, order.ID)
	return err == nil && n == 0
}

// lastDropIndex is the index of a plan's final dropoff, or -1.
func lastDropIndex(steps []resolvedStep) int {
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Action == protocol.ActionDropoff {
			return i
		}
	}
	return -1
}

// stampTime gives a partner stamp its StampedAt: the time the same grant was
// first written (prev, when it records the same grant), else now on Core's
// clock — the clock the lift stamps bins.last_lift_at with. The vacate fact is
// a lift after it, so a re-ask on a later pass must not move it forward. An
// own-lift (a) grant is never held and carries none.
func stampTime(st, prev *vacateStamp) {
	if st == nil || st.Partner == 0 || st.StampedAt != nil {
		return
	}
	if plan.SameGrant(prev, st) && prev.StampedAt != nil {
		st.StampedAt = prev.StampedAt
		return
	}
	now := clock.Now().UTC()
	st.StampedAt = &now
}

// persistStepStamp writes a stamp (nil clears it) and, when non-empty, an
// anchor onto step i of the order's PERSISTED plan, which must drop at node.
// Not a marshal of the caller's slice: loader placement patches steps_json
// without touching the in-memory plan, and writing the slice back would undo
// that patch. A step that no longer drops at node is left alone, which is the
// stamp's own rule.
func (d *Dispatcher) persistStepStamp(order *orders.Order, i int, node string, st *vacateStamp, anchor string) {
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(order.StepsJSON), &steps); err != nil {
		log.Printf("dispatch: vacated stamp order %d: steps_json unparseable: %v", order.ID, err)
		return
	}
	if i < 0 || i >= len(steps) || steps[i].Action != protocol.ActionDropoff || steps[i].Node != node {
		log.Printf("dispatch: vacated stamp order %d: step %d does not drop at %s — not stamped", order.ID, i, node)
		return
	}
	if st != nil {
		stampTime(st, steps[i].Vacate)
	}
	steps[i].Vacate = st
	if anchor != "" {
		steps[i].Anchor = anchor
	}
	j, err := json.Marshal(steps)
	if err != nil {
		log.Printf("dispatch: vacated stamp order %d: marshal: %v", order.ID, err)
		return
	}
	if err := d.db.UpdateOrderStepsJSON(order.ID, string(j)); err != nil {
		log.Printf("dispatch: vacated stamp order %d: %v", order.ID, err)
		return
	}
	order.StepsJSON = string(j)
}

// admitVacated records a grant on the in-memory plan and the persisted one, and
// says so at INFO. Its reader is a person, not code: no script, query or page
// in the tree reads it. The loader model's journal pulls (2026-11-29) counted
// these lines per asker at both plants (HOP 29, SPR 1 "(loader park)" grants);
// the "first-shift deploy check" this once named was never found (B6 row 11).
func (d *Dispatcher) admitVacated(order *orders.Order, steps []resolvedStep, i int, st *vacateStamp, asker string) {
	steps[i].Vacate = st
	d.persistStepStamp(order, i, st.Node, st, "")
	logVacated(order, st.Node, st.Bin, st.Partner, asker)
}

// logVacated is a grant's INFO line: partner 0 is the leg's own earlier lift.
func logVacated(order *orders.Order, node string, bin, partner int64, asker string) {
	if partner != 0 {
		log.Printf("dispatch: vacated: order %d drops on %s, whose bin %d partner order %d lifts first (%s)",
			order.ID, node, bin, partner, asker)
		return
	}
	log.Printf("dispatch: vacated: order %d drops on %s, whose bin %d its own earlier pickup lifts (%s)",
		order.ID, node, bin, asker)
}

// pendingSegment is the segment a release of this order would append, exactly as
// HandleOrderRelease builds it, from a private decode so the real path is not
// touched.
func (d *Dispatcher) pendingSegment(o *orders.Order) ([]resolvedStep, bool) {
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(o.StepsJSON), &steps); err != nil {
		return nil, false
	}
	seg, more, _ := splitSegment(steps, o.WaitIndex)
	if seg == nil {
		return nil, false
	}
	d.patchRedirectSegments(seg, o, more)
	// A segment that drives onto a set-down turn node is read with its
	// set-down: it places there (withSetDown).
	return withSetDown(steps, segmentStart(steps, o.WaitIndex), seg), true
}
