package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"shingocore/dispatch/plan"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

type PlanningResult struct {
	SourceNode *nodes.Node
	DestNode   *nodes.Node
	Handled    bool
	// Queued: the order waits, and its cause is on the row; the door parks it.
	Queued bool
	// Buried: the source the door picked is buried; the door's acquire plans
	// the dig from this pick, under the door's scan lock.
	Buried *BuriedError
}

type planningError struct {
	Code   string
	Detail string
	Err    error
}

// planningError code values. Each is bound to the protocol.TermCode of the same
// string, and they are matched as literals at producer and consumer sites (the
// Transient() switch, the complex-dispatch router) and serialize verbatim into
// orders.queue_reason and the skip-reason columns: renaming a constant is
// safe, changing its string is not. A terminal code on an order row comes from
// here: the planner returns one, failOrder hands it to lifecycle.Fail.
const (
	codeUnknownType   = string(protocol.TermUnknownType)
	codeStructural    = string(protocol.TermStructural)
	codeNode          = string(protocol.TermNodeError)
	codeClaimFailed   = string(protocol.TermClaimFailed)
	codeLaneLocked    = string(protocol.TermLaneLocked)
	codeReshuffle     = string(protocol.TermReshuffleError)
	codeMissingSource = string(protocol.TermMissingSource)
	codeInvalidNode   = string(protocol.TermInvalidNode)
	codeSameNode      = string(protocol.TermSameNode)
	codeNoBin         = string(protocol.TermNoBin)
	codeNoSourceBin   = string(protocol.TermNoSourceBin)
	// codeNoShuffleSlot is TRANSIENT: the reshuffle has nowhere to park blockers
	// right now. See ErrNoShuffleSlot.
	codeNoShuffleSlot = string(protocol.TermNoShuffleSlot)
	// codeBlockerClaimed is TRANSIENT: a bin the dig must move is held by an order
	// outside the compound. See store.BlockerClaimedError — the holder is a live
	// order, usually a robot mid-pickup, so the digger waits for it.
	codeBlockerClaimed = string(protocol.TermBlockerClaimed)
	// codeReadFailed is TRANSIENT: a read Core needed did not answer. Distinct
	// from codeInvalidNode, which is the same shape of question answered "there is
	// nothing there" — see read_vs_missing.go for why the two must not share a
	// disposition.
	codeReadFailed = string(protocol.TermReadFailed)
)

func (e *planningError) Error() string {
	if e == nil {
		return ""
	}
	msg := e.Detail
	if e.Err != nil {
		msg = e.Err.Error()
	}
	// Code is a persisted, compared contract (see the type doc) — carry it in the
	// error text so a logged/wrapped planningError names its code.
	if e.Code != "" {
		return fmt.Sprintf("%s: %s", e.Code, msg)
	}
	return msg
}

func (e *planningError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Transient reports whether the planning failure is contention that clears on
// its own, so the order is queued for the scanner to retry rather than failed:
//   - claim_failed: a source bin was claimed by a concurrent order between the
//     find and the claim;
//   - lane_locked: the buried source's lane is mid-reshuffle for another order;
//   - no_shuffle_slot: the dig has nowhere to park its blockers now;
//   - blocker_claimed: a bin the dig must move is held outside the compound.
//
// They clear on different timescales (a lost race, a robot's drive), so a
// report on these codes should keep them apart.
func (e *planningError) Transient() bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case codeClaimFailed, codeLaneLocked, codeNoShuffleSlot, codeBlockerClaimed, codeReadFailed:
		return true
	}
	return false
}

type PlanningHandler func(order *orders.Order, env *protocol.Envelope, payloadCode string) (*PlanningResult, *planningError)

// PlanningService validates + resolves a simple order at intake and hands it to
// its acquire — the fulfillment scanner is the single bin claimer, so the
// planner never claims, syncs manifests, or transitions the order. Its
// intake-only jobs are the shared capacity gate, move's named-source validations
// + concrete-dest resolution, and the wait's cause when the door's decision is a
// wait. It plans no dig: the door's acquire does, from the door's pick, under the
// scan lock the door holds (door.go). It therefore does not depend on the
// bin-manifest or lifecycle services.
type PlanningService struct {
	db       *store.DB
	resolver NodeResolver
	finder   *SourceFinder
	laneLock *LaneLock
	// pure is the Dispatcher's planner (dispatch/plan): a move's group
	// destination is chosen there. Set by NewDispatcher.
	pure  *plan.Planner
	debug func(string, ...any)

	createCompound func(parentOrder *orders.Order, plan *ReshufflePlan, dig *digLaneTake) error

	handlers map[protocol.OrderType]PlanningHandler
	// ahead: the types whose handler is planTransport, whose questions a door
	// can ask before the row exists (decideTransport). Registering another
	// handler for a type takes it out.
	ahead map[protocol.OrderType]bool
}

func newPlanningService(db *store.DB, resolver NodeResolver, finder *SourceFinder, laneLock *LaneLock, debug func(string, ...any), createCompound func(*orders.Order, *ReshufflePlan, *digLaneTake) error) *PlanningService {
	s := &PlanningService{
		db:             db,
		resolver:       resolver,
		finder:         finder,
		laneLock:       laneLock,
		debug:          debug,
		createCompound: createCompound,
		handlers:       make(map[protocol.OrderType]PlanningHandler),
	}
	// One planTransport folds the plain family (plainFamily). The handler map
	// is type-keyed, but planTransport reads order.SourceIntent (the label→data
	// field), so one handler serves every plain type, and each is decided ahead
	// of its row.
	s.ahead = map[protocol.OrderType]bool{}
	for _, t := range plainFamily {
		s.Register(t, s.planTransport)
	}
	for _, t := range plainFamily {
		s.ahead[t] = true
	}
	return s
}

// extractRemainingUOP reads the remaining_uop field of the OrderRequest the
// envelope carries. Returns nil if the field is absent or unparseable.
//
// An order request's payload IS the OrderRequest (protocol.NewEnvelope marshals
// it directly); only a data-channel envelope wraps its body in protocol.Data.
// This used to unwrap a Data first, found an empty body on every real request,
// and so dropped the Material page's count on every move.
func extractRemainingUOP(env *protocol.Envelope) *int {
	if env == nil || len(env.Payload) == 0 {
		return nil
	}
	var req struct {
		RemainingUOP *int `json:"remaining_uop,omitempty"`
	}
	if err := json.Unmarshal(env.Payload, &req); err != nil {
		return nil
	}
	return req.RemainingUOP
}

// extractCountRow reads the row of the sender's station log the OrderRequest's
// remaining_uop stands at (its log_era and log_id): zero for none (an older
// Edge's request, or a malformed one).
// PIN: TestCountRow_TheRequestsRowUnderItsStation
func extractCountRow(env *protocol.Envelope) (era, id int64) {
	if env == nil || len(env.Payload) == 0 {
		return 0, 0
	}
	var req struct {
		LogEra int64 `json:"log_era,omitempty"`
		LogID  int64 `json:"log_id,omitempty"`
	}
	if err := json.Unmarshal(env.Payload, &req); err != nil {
		return 0, 0
	}
	return req.LogEra, req.LogID
}

func (s *PlanningService) dbg(format string, args ...any) {
	if s.debug != nil {
		s.debug(format, args...)
	}
}

func (s *PlanningService) Register(orderType protocol.OrderType, handler PlanningHandler) {
	s.handlers[orderType] = handler
	delete(s.ahead, orderType)
}

// decidesAhead reports whether an order of this type is planned by
// planTransport, so its decision can be taken before its row is born.
func (s *PlanningService) decidesAhead(t protocol.OrderType) bool {
	return s.ahead[t]
}

// Handles reports whether a planner is registered for an order type — that is,
// whether Core can actually carry out an order of this kind.
//
// It exists so intake can refuse a type before writing a row, using the same
// map Plan consults rather than a second list of valid types written down
// somewhere else. A hand-maintained allow-list would be a copy of this, kept
// equal by nobody, and the first thing to disagree with it would be a planner
// registered at runtime.
func (s *PlanningService) Handles(t protocol.OrderType) bool {
	_, ok := s.handlers[t]
	return ok
}

func (s *PlanningService) Plan(order *orders.Order, env *protocol.Envelope, payloadCode string) (*PlanningResult, *planningError) {
	handler, ok := s.handlers[order.OrderType]
	if !ok {
		return nil, &planningError{
			Code:   codeUnknownType,
			Detail: fmt.Sprintf("unknown order type: %s", order.OrderType),
		}
	}
	return handler(order, env, payloadCode)
}

// disposeSource maps the shared SourceFinder's answer for one intent to caller
// return values: on OutcomeFound the bin and its node with proceed=true; on
// every other outcome the queue, reshuffle or terminal result with
// proceed=false. The disposition lives in the finder, so intake and scanner
// replay agree. The answer is taken before the row exists (decideTransport)
// and disposed of on the born row, hence two calls.
func (s *PlanningService) disposeSource(order *orders.Order, res SourceResult) (*bins.Bin, *nodes.Node, *PlanningResult, *planningError, bool) {
	// mapFinderOutcome is the shared admission point (see finder_outcome.go):
	// unknown outcomes fail loudly there, so every arm here is explicit and
	// the old behavior-bearing default (anything-unknown parked as Wait,
	// forever, silently) is gone.
	switch MapFinderOutcome(res) {
	case OutcomeFound:
		return res.Bin, res.Node, nil, nil, true
	case OutcomeReshuffle:
		return nil, nil, &PlanningResult{Buried: res.Buried}, nil, false
	case OutcomeStructural:
		s.dbg("plan: order %d structural — %s: %s", order.ID, res.TermCode, res.Err)
		return nil, nil, nil, &planningError{Code: res.TermCode, Detail: res.Err.Error(), Err: res.Err}, false
	default: // OutcomeWait — the only remaining member
		s.setQueueReason(order, res.QueueCode, res.QueueCause, res.QueueParams)
		return nil, nil, &PlanningResult{Queued: true}, nil, false
	}
}

// setQueueReason is the planning side's door onto the queue-reason columns —
// the package-local name for WriteQueueDetail, which holds the decision.
//
// NO BOOL HERE, deliberately: nothing on the planning path asks whether a wait
// was new. The door returns one and this drops it, rather than every planning
// call site growing a discard.
func (s *PlanningService) setQueueReason(order *orders.Order, code protocol.QueueCode, cause QueueCause, params QueueParams) {
	WriteQueueDetail(s.db, log.Printf, "dispatch", order, code, cause, params)
}

// planTransport is the one planner for the plain family (plainFamily):
// retrieve, retrieve_empty and move (the former planMove), on order.SourceIntent
// (stamped at intake by SourceIntentForType): SourcesEmpty sources an empty
// carrier, SourceIntentLocal is a node-local move with its own validations,
// SourceIntentFull a payload-matched retrieve. Intake does not claim: the
// scanner is the one claim point. It validates, resolves the source, gates
// capacity and resolves a move's dest; a buried source goes back to the door,
// whose acquire plans the dig. It is decideTransport (reads) then
// applyTransport (writes): the wire door calls them apart, deciding before its
// INSERT; a caller holding a born row calls this.
func (s *PlanningService) planTransport(order *orders.Order, env *protocol.Envelope, payloadCode string) (*PlanningResult, *planningError) {
	var cart *bins.Bin
	if order.NamedBinID != nil {
		cart, _ = s.db.GetBin(*order.NamedBinID)
	}
	return s.applyTransport(order, env, s.decideTransport(order, payloadCode, cart))
}

// transportDecision is what planTransport reads, taken in the order it asks and
// stopping where it stops: each field is set only when every question before it
// let the order through.
type transportDecision struct {
	// refused: a move's named source is missing or unknown, or it is the
	// destination.
	refused *planningError
	// blocked: the destination has no room; capacity says why.
	blocked  bool
	capacity CapacityBlock
	// pick: the finder's answer, asked once the gate is clear.
	picked bool
	pick   SourceResult
	// destNode: the destination row, read once the pick found a bin.
	// destErr is that read's failure, or the same read's before the gate.
	destNode *nodes.Node
	destErr  error
	// byContents: a move that names its bin, its drop chosen by what the bin
	// holds before the gate (byContentsDrop); nil keeps the authored one.
	// byContentsWhy is the log's sentence.
	byContents    *nodes.Node
	byContentsWhy string
	// contained: a move of a contained part to its press's outbound, the
	// containment node it goes to instead (containmentDivert); nil keeps the
	// drop.
	contained *nodes.Node
	// group: a group destination's chosen child, or why none (groupErr).
	group    *nodes.Node
	groupErr error
}

// unread is the read that failed where the decision stopped at one; nil for what it
// found, and for a wait it has already, whose read the scanner asks again.
func (d transportDecision) unread() error {
	if d.refused != nil {
		return failedIn(d.refused.Err)
	}
	return failedIn(d.destErr)
}

// containedDrop is the plain move's containment divert (containmentDivert):
// the containment node the gate then asks about, else gateNode as it was. A
// containment destination inside a group parks the move (d.blocked).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (s *PlanningService) containedDrop(d *transportDecision, order *orders.Order, gateNode string) string {
	c, memberOf := containmentDivert(s.db, order, gateNode, s.dbg)
	switch {
	case memberOf != nil:
		d.blocked, d.capacity = true, containmentMemberBlock(order, c, memberOf)
	case c != nil:
		d.contained = c
		return c.Name
	}
	return gateNode
}

// Plan is the pick as the builder writes it (orders.plan): a bin when the
// finder found one with the destination clear, else nothing; and, when the
// decision moved the drop (a cart's by-contents drop, a group's chosen child),
// that drop as Dest, which the INSERT writes as the row's delivery. A drop the
// decision kept is written as the station asked it (a dot-notation name is
// stored as-is). A station's move holds its settled drop from its issue when it
// is one carrier's at a time (CreateInboundOrder), so the drop it holds is the
// one it goes to; applyTransport's write of the same node after is a no-op.
func (d transportDecision) Plan() plan.Plan {
	if d.refused != nil || d.blocked || !d.picked || d.pick.Outcome != OutcomeFound {
		return plan.Plan{}
	}
	p := plan.Plan{Outcome: plan.OutcomeFound, Bin: d.pick.Bin, Node: d.pick.Node}
	switch {
	case d.group != nil:
		p.Dest = d.group
	case d.byContents != nil:
		p.Dest = d.byContents
	case d.contained != nil:
		p.Dest = d.contained
	}
	return p
}

// moveSource is a move's named source. A move that names none, one that is not there,
// or the node it goes to is refused; unread is either end's read that failed.
func (s *PlanningService) moveSource(order *orders.Order) (src *nodes.Node, refused *planningError, unread error) {
	if order.SourceNode == "" {
		return nil, &planningError{Code: codeMissingSource, Detail: "move order requires source_node"}, nil
	}
	src, err := s.db.GetNodeByDotName(order.SourceNode)
	if err != nil {
		return nil, &planningError{Code: codeInvalidNode, Detail: fmt.Sprintf("source node %q not found", order.SourceNode), Err: err}, nil
	}
	dest, err := s.db.GetNodeByDotName(order.DeliveryNode)
	if readFailed(err) {
		return nil, nil, err
	}
	if err == nil && src.ID == dest.ID {
		return nil, &planningError{Code: codeSameNode, Detail: fmt.Sprintf("source and destination are the same node (%s)", src.Name)}, nil
	}
	return src, nil, nil
}

// decideTransport asks planTransport's questions and writes nothing, so a door
// can ask them before its row exists. An order with no id yet asks as nobody's
// dig, which is what a fresh id is too: no dig names it.
func (s *PlanningService) decideTransport(order *orders.Order, payloadCode string, cart *bins.Bin) transportDecision {
	var d transportDecision
	isEmpty := SourcesEmpty(order.SourceIntent)
	isMove := order.SourceIntent == SourceIntentLocal
	var moveSrc *nodes.Node

	// A PULL OF TOPS & BOTTOMS ONLY IS REFUSED AT INTAKE when its delivery is
	// no fed press's outside carrying the part (pressFor) or it names no
	// inbound source: it would wait for ever, since a stated want never widens.
	// A read that did not answer is no refusal; the find asks again and waits.
	if order.Want == protocol.TopsAndBottomsOnly {
		press, refusal, err := pressFor(s.db, order.PayloadCode, order.DeliveryNode)
		switch {
		case err == nil && refusal != "":
			d.refused = &planningError{Code: codeStructural, Detail: refusal}
			return d
		case order.SourceNode == "":
			if press == "" {
				press = order.DeliveryNode
			}
			d.refused = &planningError{Code: codeMissingSource, Detail: fmt.Sprintf("%s names no inbound source", press)}
			return d
		}
	}

	// move's named-source validations are load-bearing and MUST run BEFORE the
	// shared capacity gate: a missing/same-node move is invalid regardless of
	// capacity (it would produce a fleet order with src == dst, which the fleet
	// cancels). Failing fast surfaces the bug at submit time rather than letting
	// the order sit queued forever on a reason that would never clear.
	if isMove {
		if moveSrc, d.refused, d.destErr = s.moveSource(order); moveSrc == nil {
			return d
		}
	}

	// The dropoff-capacity gate, above source resolution: a reshuffle's
	// retrieve is the delivery, and AdvanceCompoundOrder does not re-check
	// capacity, so resolving first could drive a bin into an occupied line.
	// A move that names its bin has its drop chosen first (byContentsDrop).
	// PIN: TestDeadlockGate_PlainRetrieveToOccupiedLine_Gated
	gateNode := order.DeliveryNode
	if isMove && order.NamedBinID != nil {
		if d.byContents, d.byContentsWhy = s.byContentsDrop(order, cart); d.byContents != nil {
			gateNode = d.byContents.Name
		}
	}
	// A WINDOW'S PUSH STILL NAMING ITS GROUP HERE IS ONE ITS ADMISSION PARKED: the cap
	// below would admit one whose gap an ask covers, so it is the chooser's again.
	if d.byContents == nil && cart != nil && WindowPushShaped(order) {
		if group, err := s.db.GetNodeByDotName(gateNode); err == nil && group != nil && group.NodeTypeCode == protocol.NodeClassNGRP {
			c := s.pure.ChoosePush(plan.PushAsk{Group: group, Source: order.SourceNode,
				Stated: binresolver.KnownCarrier(cart), Asker: digAskerFor(order)})
			switch {
			case c.Applies && c.Slot == nil:
				d.blocked, d.capacity = true, PushParkBlock(gateNode, c)
				return d
			case c.Applies:
				d.byContents, d.byContentsWhy = c.Slot, c.Why
				gateNode = c.Slot.Name
			}
		}
	}
	// A CONTAINED PART'S MOVE TO ITS PRESS'S OUTBOUND GOES TO CONTAINMENT, by the
	// rule the multi-step leg follows (containmentDivert): the press's claim is
	// the route, and the gate asks about the containment node.
	if isMove {
		if gateNode = s.containedDrop(&d, order, gateNode); d.blocked {
			return d
		}
	}
	if d.blocked, d.capacity = CheckDropoffCapacity(s.db, gateNode, order.ID); d.blocked {
		return d
	}

	intent := IntentFull
	if isEmpty {
		intent = IntentEmpty
	}
	// A move for one cart picks that cart (read once by the door): the find
	// scopes the source, and with two bins there would return the other. The
	// issue holds it (reservations.NamedBinSQL); a buried cart is the gate's
	// to dig out at dispatch.
	if cart != nil && isMove {
		d.picked, d.pick = true, SourceResult{Outcome: OutcomeFound, Bin: cart, Node: moveSrc}
	} else {
		d.picked, d.pick = true, s.finder.FindSource(order, intent)
	}
	if d.pick.Outcome != OutcomeFound {
		return d
	}

	if d.destNode, d.destErr = s.db.GetNodeByDotName(gateNode); d.destErr != nil {
		return d
	}

	// A synthetic NGRP destination is re-resolved to a concrete child, for an
	// empty as for a move: intake leaves a full group's name on the order, and
	// the scanner dispatches order.DeliveryNode verbatim, so the child must
	// land on the order here (applyTransport). Still full is a race: re-queue.
	// A kanban ask arrives pre-resolved.
	if (isMove || isEmpty) && d.destNode.IsSynthetic && d.destNode.NodeTypeCode == protocol.NodeClassNGRP && s.resolver != nil {
		result, rErr := s.pure.StoreDestination(d.destNode, payloadCode,
			binresolver.UnknownBinType("plan-move: order holds no bin and no hold"), digAskerFor(order))
		if rErr != nil {
			d.groupErr = rErr
		} else {
			d.group = result.Node
		}
	}
	return d
}

// holdFullOnForeignCarrier stores a full on a carrier its part may not ride,
// held (bins.quality_hold, hold_by naming the rule), rather than refusing it:
// a produce press whose carrier changes fills the outgoing part into incoming
// carriers, and the move out of the press must still go. Every finder passes a
// held bin by; a person clears it. The finder decides (plan.Plan's
// ForeignCarrier); this writes the marker in one guarded UPDATE. A failure
// logs and stores the bin unheld.
func (s *PlanningService) holdFullOnForeignCarrier(pick SourceResult) {
	if !pick.ForeignCarrier || pick.Bin == nil {
		return
	}
	bin := pick.Bin
	carrier := bin.BinTypeCode
	if carrier == "" {
		carrier = fmt.Sprintf("#%d", bin.BinTypeID)
	}
	by := fmt.Sprintf("carrier-rule: %s may not ride %s", bin.PayloadCode, carrier)
	if held, err := s.db.HoldBinForCarrierRule(bin.ID, by); err != nil {
		log.Printf("dispatch: hold bin %d (%s): %v", bin.ID, by, err)
	} else if held {
		log.Printf("dispatch: bin %d stored held — %s", bin.ID, by)
	}
}

// keepDeclaredCount writes the operator's declared release-correction count, with the
// row of the station's log it stands at, so the scanner, the claim point with
// no envelope, seeds the same claim and manifest sync (ClaimForDispatch:
// nil plain, >0 syncs, <=0 clears). Only a move carries it; an empty
// carrier forces nil.
func (s *PlanningService) keepDeclaredCount(order *orders.Order, env *protocol.Envelope) {
	var remainingUOP *int
	var logEra, logID int64
	if !SourcesEmpty(order.SourceIntent) {
		remainingUOP = extractRemainingUOP(env)
	}
	if remainingUOP != nil {
		logEra, logID = extractCountRow(env)
	}
	order.RemainingUOP, order.RemainingUOPLogEra, order.RemainingUOPLogID = remainingUOP, logEra, logID
	if err := s.db.UpdateOrderRemainingUOP(order.ID, remainingUOP, logEra, logID); err != nil {
		log.Printf("dispatch: persist remaining_uop for order %d: %v", order.ID, err)
	}
}

// applyTransport disposes of a decision on the born row: every write
// planTransport makes, in the order it made them.
func (s *PlanningService) applyTransport(order *orders.Order, env *protocol.Envelope, d transportDecision) (*PlanningResult, *planningError) {
	isEmpty := SourcesEmpty(order.SourceIntent)
	isMove := order.SourceIntent == SourceIntentLocal

	s.keepDeclaredCount(order, env)

	if err := d.unread(); err != nil {
		ParkUnread(s.db, log.Printf, "dispatch", order, protocol.QueueWaitingForSlot, err)
		return &PlanningResult{Queued: true}, nil
	}
	if d.refused != nil {
		return nil, d.refused
	}
	if d.blocked {
		s.dbg("transport: order %d queued — %s", order.ID, d.capacity.Cause)
		s.setQueueReason(order, protocol.QueueWaitingForSlot, d.capacity.Cause, d.capacity.Params)
		return &PlanningResult{Queued: true}, nil
	}

	// The source's dispositions live in disposeSource so intake and scanner-replay
	// cannot drift on them. A buried source comes back as Buried: the scanner is
	// the one reshuffle planner, and the door's acquire plans the dig from this
	// pick, behind the scanner's own copy of this gate and under the scan lock the
	// door holds (door.go; Scanner's OutcomeReshuffle arm).
	_, sourceNode, pr, pe, ok := s.disposeSource(order, d.pick)
	if !ok {
		return pr, pe
	}
	s.dbg("transport: order %d source resolvable at node=%s (intent=%q) — queuing for scanner claim", order.ID, sourceNode.Name, order.SourceIntent)

	if d.destErr != nil {
		return nil, &planningError{Code: codeNode, Detail: d.destErr.Error(), Err: d.destErr}
	}
	destNode := d.destNode

	if isMove || isEmpty {
		if d.groupErr != nil {
			// The row says why (CauseNGRPResolve, the complex path's cause for the
			// same fact): a blank row is a wait nobody can explain.
			if databaseFault(d.groupErr) {
				ParkUnread(s.db, log.Printf, "dispatch", order, protocol.QueueWaitingForSlot, d.groupErr)
			} else {
				s.dbg("move: dest group %s unresolved (%v), queuing order %d", order.DeliveryNode, d.groupErr, order.ID)
				s.setQueueReason(order, protocol.QueueWaitingForSlot, CauseNGRPResolve,
					QueueParams{Destination: order.DeliveryNode})
			}
			return &PlanningResult{Queued: true}, nil
		}
		if d.group != nil {
			s.dbg("move: dest NGRP %s resolved -> %s for order %d", order.DeliveryNode, d.group.Name, order.ID)
			destNode = d.group
			order.DeliveryNode = destNode.Name
			if err := s.db.UpdateOrderDeliveryNode(order.ID, destNode.Name); err != nil {
				log.Printf("dispatch: update order %d delivery_node: %v", order.ID, err)
			}
		}
		// A contained part's move goes to containment (decideTransport): the row
		// says so, since the scanner dispatches to its delivery. A group
		// containment area's chosen child was written just above.
		if d.contained != nil && d.group == nil && order.DeliveryNode != destNode.Name {
			log.Printf("dispatch: move %d: payload %s is contained — to %s instead of %s",
				order.ID, order.PayloadCode, destNode.Name, order.DeliveryNode)
			order.DeliveryNode = destNode.Name
			if err := s.db.UpdateOrderDeliveryNode(order.ID, destNode.Name); err != nil {
				log.Printf("dispatch: update order %d delivery_node: %v", order.ID, err)
			}
		}
		// The carrier goes where it goes by what it holds instead
		// (place_by_contents.go): chosen before the gate for a move that names
		// its bin, else here, by the count this move declares.
		if isMove {
			home := d.byContents
			switch {
			case home != nil:
				log.Printf("dispatch: move %d: %s", order.ID, d.byContentsWhy)
			case order.NamedBinID == nil || order.RemainingUOP != nil:
				// A move that names its bin was asked before the gate by the
				// bin's own count; it is asked again only for a count it
				// declares, which the decision could not see.
				home = s.placeByContentsMove(order, d.pick)
			}
			if home != nil {
				// RE-AIMED AFTER ITS ISSUE, by a count the move declares: a
				// station's move that held its settled drop from its issue
				// (Need.Window) lets go of that row first, so none is left on a
				// drop it is not going to. Its acquire holds the new one
				// (holdPosition). A move that held nothing deletes no row.
				if destNode != nil && home.ID != destNode.ID {
					if err := s.db.ReleaseSlotReservation(destNode.ID, order.ID); err != nil {
						log.Printf("dispatch: move %d could not let go of %s: %v", order.ID, destNode.Name, err)
					}
				}
				destNode = home
				order.DeliveryNode = home.Name
				if err := s.db.UpdateOrderDeliveryNode(order.ID, home.Name); err != nil {
					log.Printf("dispatch: update order %d delivery_node: %v", order.ID, err)
				}
			}
		}
		// A same-node move is impossible and would waste a fleet order. Move
		// only: an empty's source is the finder's choice, so the same condition
		// should pick another empty rather than refuse the order.
		if isMove && sourceNode.ID == destNode.ID {
			return nil, &planningError{Code: codeSameNode, Detail: fmt.Sprintf("source and destination are the same node (%s)", sourceNode.Name)}
		}
		if isMove {
			s.holdFullOnForeignCarrier(d.pick)
		}
	}

	// The claim-move to the scanner: the door's acquire claims (with the persisted
	// RemainingUOP), reserves the dropoff, and dispatches — the single claim point.
	// Intake holds only what a station's move declares at its issue (its cart, and
	// its settled drop when that is one carrier's at a time); the scanner's acquire
	// holds the rest for every plain family.
	return &PlanningResult{
		SourceNode: sourceNode,
		DestNode:   destNode,
	}, nil
}

func (s *PlanningService) planBuriedReshuffle(order *orders.Order, buried *BuriedError) (*PlanningResult, *planningError) {
	// Asks a different question from admission and must not delegate: a
	// buried retrieve is buried by construction, so admission's reachability
	// arm would refuse every plan (docs/lanes.md, "Who asks admission").
	// IsLocked, not DigOwner: it fails closed, and this caller cannot report.
	if s.laneLock.IsLocked(buried.LaneID) {
		return nil, &planningError{Code: codeLaneLocked, Detail: fmt.Sprintf("lane %d is locked by another reshuffle", buried.LaneID)}
	}
	// Three outcomes: a lane that does not answer parks (the scanner's retry
	// re-drives it), a lane that is not there is terminal, a lane goes on.
	lane, err := s.db.GetNode(buried.LaneID)
	if readFailed(err) {
		ParkUnread(s.db, log.Printf, "dispatch", order, protocol.QueueWaitingForSlot, err)
		return nil, &planningError{
			Code:   codeReadFailed,
			Detail: fmt.Sprintf("could not read lane %d, retrying: %v", buried.LaneID, err),
			Err:    err,
		}
	}
	if err != nil || lane == nil {
		return nil, &planningError{
			Code:   codeInvalidNode,
			Detail: plan.ConfigFailureID("lane node", buried.LaneID),
			Err:    err,
		}
	}
	if lane.ParentID == nil {
		return nil, &planningError{
			Code:   codeInvalidNode,
			Detail: fmt.Sprintf("config failure: lane %s is not in a node group, so it has nowhere to park a blocker", lane.Name),
		}
	}
	// The asker is the order that will own this dig (the TryLock below is in
	// order.ID's name), so right of way exempts a lane this order already
	// digs. The dig does not count its own delivery as parking (planUnbury).
	// A destination that does not resolve excludes nothing.
	deliverTo, err := s.db.GetNodeByDotName(order.DeliveryNode)
	if readFailed(err) {
		ParkUnread(s.db, log.Printf, "dispatch", order, protocol.QueueWaitingForSlot, err)
		return nil, &planningError{
			Code:   codeReadFailed,
			Detail: fmt.Sprintf("could not read destination %q while planning the dig, retrying: %v", order.DeliveryNode, err),
			Err:    err,
		}
	}
	plan, err := PlanReshuffle(s.db, buried.Bin, buried.Slot, lane, *lane.ParentID, digAskerFor(order), deliverTo)
	if err != nil {
		// No free shuffle slot is congestion: wait and retry. Right of way is
		// asked first: it names an order, and the dig is not started (no lock
		// is held yet). Other failures here are lane geometry and terminal.
		if held, ok := errors.AsType[*DigParkingHeldError](err); ok {
			// Name the holder of that parking, and its kind (a reshuffle, or a
			// dig row that is not an excavation's, which clear on different
			// events: CauseDemandHoldsParking).
			parkingCause := CauseDigHoldsParking
			if !held.HolderIsExcavation {
				parkingCause = CauseDemandHoldsParking
			}
			s.setQueueReason(order, protocol.QueueStorageRearranging, parkingCause,
				buriedIn(s.db, QueueParams{Lane: held.Lane, Payload: order.PayloadCode,
					DigOrderID: digWaitByLaneName(s.db, s.laneLock, held.Lane)}))
			return nil, &planningError{Code: codeNoShuffleSlot, Detail: fmt.Sprintf("cannot plan reshuffle yet: %v", err), Err: err}
		}
		// The mouth's two refusals, both transient: a lane another order owns,
		// a lane nobody could read. Asked of the sentinel, since the dug lane's
		// own granted mouth refuses with it too (plan.DugMouthGrantedError).
		if errors.Is(err, ErrLaneMouthHeld) {
			s.setQueueReason(order, protocol.QueueStorageRearranging, CauseLaneHeldTraffic,
				buriedIn(s.db, QueueParams{Lane: mouthHeldLane(err), Payload: order.PayloadCode}))
			return nil, &planningError{Code: codeNoShuffleSlot, Detail: fmt.Sprintf("cannot plan reshuffle yet: %v", err), Err: err}
		}
		if _, ok := errors.AsType[*MouthUnreadableError](err); ok {
			// CauseLaneHeldUnreadable is already the tree's word for "this is an
			// absence of an answer, not a busy lane" — the exact distinction this
			// error exists to preserve.
			s.setQueueReason(order, protocol.QueueStorageRearranging, CauseLaneHeldUnreadable,
				QueueParams{Payload: order.PayloadCode})
			return nil, &planningError{Code: codeReadFailed, Detail: fmt.Sprintf("cannot count the parking pool: %v", err), Err: err}
		}
		if errors.Is(err, ErrNoShuffleSlot) {
			return nil, &planningError{Code: codeNoShuffleSlot, Detail: fmt.Sprintf("cannot plan reshuffle yet: %v", err), Err: err}
		}
		// A read failure in the planner parks, as the lane read above does. A
		// slot with no name is configuration, asked first: the demand fails with
		// the slot named by id (NamelessSlotError).
		if isNamelessSlot(err) {
			return nil, &planningError{Code: codeReshuffle, Detail: err.Error(), Err: err}
		}
		// ErrSlotNotInLane is asked first and deliberately: readFailed() is true for
		// any non-nil error that is not sql.ErrNoRows, so the genuine configuration
		// fault would otherwise park forever under a cause nothing can clear.
		if !errors.Is(err, ErrSlotNotInLane) && readFailed(err) {
			ParkUnread(s.db, log.Printf, "dispatch", order, protocol.QueueWaitingForSlot, err)
			return nil, &planningError{
				Code:   codeReadFailed,
				Detail: fmt.Sprintf("could not read the lane while planning the dig, retrying: %v", err),
				Err:    err,
			}
		}
		return nil, &planningError{Code: codeReshuffle, Detail: fmt.Sprintf("cannot plan reshuffle: %v", err), Err: err}
	}
	// The asker the planner got: this dig is the demand's own, so a mouth
	// hold it carries on the lane upgrades to the dig rather than refusing it.
	// Orders at the lane's mark do not refuse it (stagedAtMarkOnLane). The
	// lane is taken in the demand's hand with the legs (digLaneTake).
	if err := s.createCompound(order, plan, &digLaneTake{laneID: buried.LaneID, asker: digAskerFor(order),
		staged: stagedAtMarkOnLane(s.db, buried.LaneID)}); err != nil {
		if digLaneRefused(err) {
			return nil, &planningError{Code: codeLaneLocked, Detail: "lane locked concurrently"}
		}
		// A blocker held outside the compound is congestion: the commonest
		// holder is a robot driving that bin out of the lane. Park with a cause;
		// the bin's moves and the holder's terminal fire events the scanner
		// re-plans on.
		if errors.Is(err, store.ErrBlockerClaimed) {
			// Two refusals, two releasers: digBlockerCause reads them apart, and
			// the scanner re-derives the same cause off the wait error.
			s.setQueueReason(order, protocol.QueueStorageRearranging, digBlockerCause(err),
				buriedIn(s.db, QueueParams{Lane: lane.Name, Payload: order.PayloadCode,
					HolderOrderID: promisedHolder(err)}))
			return nil, &planningError{
				Code:   codeBlockerClaimed,
				Detail: fmt.Sprintf("cannot dig yet: %v", err),
				Err:    err,
			}
		}
		// THE VERDICT RE-ASKED IN THE HAND REFUSED IT (plan.DigStillFits): the
		// same two refusals the plan-time arms above answer, answered the same way.
		if errors.Is(err, ErrLaneMouthHeld) {
			s.setQueueReason(order, protocol.QueueStorageRearranging, CauseLaneHeldTraffic,
				buriedIn(s.db, QueueParams{Lane: mouthHeldLane(err), Payload: order.PayloadCode}))
			return nil, &planningError{Code: codeNoShuffleSlot, Detail: fmt.Sprintf("cannot dig yet: %v", err), Err: err}
		}
		if errors.Is(err, ErrNoShuffleSlot) {
			return nil, &planningError{Code: codeNoShuffleSlot, Detail: fmt.Sprintf("cannot dig yet: %v", err), Err: err}
		}
		return nil, &planningError{Code: codeReshuffle, Detail: fmt.Sprintf("cannot create compound order: %v", err), Err: err}
	}
	// createCompound already began the reshuffle and dispatched the first
	// child. Do not add a second advanceCompound here: two advances within
	// milliseconds dispatch a second child before the first leaves.
	// Scar: dispatch-single-advance-after-create
	s.dbg("retrieve: compound reshuffle created for order %d: %d steps", order.ID, len(plan.Steps))
	return &PlanningResult{Handled: true}, nil
}

// mouthHeldLane names the lane an ErrLaneMouthHeld refusal is about: the
// parking lane whose mouth is held, or the dug lane whose mouth is granted.
func mouthHeldLane(err error) string {
	if parking, ok := errors.AsType[*LaneMouthHeldParkingError](err); ok {
		return parking.Lane
	}
	if dug, ok := errors.AsType[*plan.DugMouthGrantedError](err); ok {
		return dug.Lane
	}
	return ""
}
