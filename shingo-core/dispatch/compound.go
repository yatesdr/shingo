package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/protocol/clock"
	dplan "shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// reshuffleFailDetail is gone with the transition it named: a dig leg's
// failure re-plans the demand (ReshuffleLegFailedDetail).

// ReshuffleDissolveDetail marks a child cancelled because its DIG was abandoned,
// not because anything went wrong with it.
//
// It is read in two places and must be one string in both: the terminal arm below
// tells a dissolve from a failure by it, and the engine's cancel wiring keys the
// dissolve re-drive on it. A dissolved compound reaching the failure cascade
// would terminate the demand the dissolve exists to keep alive, and a re-drive
// that fired on every cancel would advance compounds in the middle of an operator
// teardown — both are one string apart from correct, which is why there is one
// constant and no second spelling.
const ReshuffleDissolveDetail = "reshuffle dissolved: the dig's plan went stale; re-planning"

// reshuffleDissolveDetail is the in-package spelling of the same constant.
const reshuffleDissolveDetail = ReshuffleDissolveDetail

// ReshuffleLegFailedDetail marks a chapter closed because one of its legs
// failed or was swept: the demand goes back to be re-planned rather than down
// with it. A dig failing is congestion and the demand still exists; only the
// demand's own work failing fails it. It is the same ending as a dissolve
// (close the chapter, re-queue the parent) with a different string, because
// the two are different facts a reader counting them must tell apart.
// PIN: TestGate1_AChapterWhoseLastLegFailedDoesNotHauntTheNextOne
const ReshuffleLegFailedDetail = "reshuffle dissolved: a dig leg failed; the demand re-plans"

// reshuffleLegFailedDetail is the in-package spelling of the same constant.
const reshuffleLegFailedDetail = ReshuffleLegFailedDetail

// IsChapterEndCancel reports whether a child's cancel reason means "this
// chapter is over", as opposed to any of the teardowns that mean "this compound
// is over".
//
// It exists so the engine's cancelled-child arm and the generation split read
// ONE list. Both were keyed on the dissolve string alone; a second ending
// spelled at two sites is how the first one nearly got a third spelling. The
// distinction is load-bearing in both directions: re-driving on every child
// cancel put an advance in the middle of every operator teardown, and re-driving
// on none of them leaves the disposition to the 30-second sweep.
func IsChapterEndCancel(reason string) bool {
	for _, d := range ChapterEndCancelDetails() {
		if reason == d {
			return true
		}
	}
	return false
}

// ChapterEndCancelDetails is the same list for readers that need it as DATA
// rather than as a predicate — a SQL `= ANY(...)`, in practice.
//
// It exists because soakstat's dissolve metric counted `ReshuffleDissolveDetail`
// alone and so under-reported every chapter that ended by a leg failing: a third
// spelling of the list this function was extracted to prevent.
// The predicate is now defined over this, so the two cannot drift.
func ChapterEndCancelDetails() []string {
	return []string{ReshuffleDissolveDetail, ReshuffleLegFailedDetail}
}

// compoundGenerations splits a compound's children into the chapter still open
// and the closed ones behind it, and reports whether anything was superseded.
// A parent that dissolves and re-plans accumulates children across
// generations, and a completion question asked of all of them answers about
// two digs at once. A child is in a closed chapter iff it is terminal (a leg
// still executing under an old plan stays visible) and its id is at or below
// the newest chapter-ending child's (ids are monotonic; sequence numbers
// restart per plan). Completion reads the open chapter; the demand's ledger
// keeps everything. superseded says whether anything closed, boundary where.
// PIN: TestCompoundGenerations_ALaterLegOfTheSamePlanReadsAsTheNextChapter
func compoundGenerations(children []*orders.Order) (open []*orders.Order, superseded bool) {
	var boundary int64
	for _, c := range children {
		if !endsItsChapter(c) {
			continue
		}
		if !superseded || c.ID > boundary {
			boundary = c.ID
		}
		superseded = true
	}
	for _, c := range children {
		if superseded && protocol.IsTerminal(c.Status) && c.ID <= boundary {
			continue // a closed chapter
		}
		open = append(open, c)
	}
	return open, superseded
}

// endsItsChapter reports whether this child is where a generation stopped:
// failed (not on configuration), or cancelled carrying a chapter-end marker,
// so its plan will not finish. A demand survives its dig's failure, so a
// failed or swept leg must stop counting against the next chapter. An
// arbitrary cancel is not a chapter end (an operator cancelling a compound
// cancels its legs, and re-queuing the parent would resurrect stopped work),
// and a config fault is not congestion: no re-plan invents a node, so it falls
// through to the disposition arm, which fails the demand loudly.
// PIN: TestGate1_AChapterWhoseLastLegFailedDoesNotHauntTheNextOne
func endsItsChapter(c *orders.Order) bool {
	if c.Status == StatusFailed {
		return !dplan.IsConfigFailure(c.ErrorDetail)
	}
	return c.Status == StatusCancelled && IsChapterEndCancel(c.ErrorDetail)
}

// digWasDissolved reports that the open chapter has closed and no new one has
// been opened, so the parent belongs back in the acquiring set: something was
// superseded and nothing is left open. It does not route the parent itself:
// dissolveCompound is reachable under the scanner's non-reentrant scanMu, and
// the cancels' events fire synchronously on this goroutine; the
// EventOrderCancelled handler (engine/wiring.go) hops to a new goroutine for
// the advance that reaches this arm. PIN: TestAdvanceCompoundOrder_CancelledChildRequeuesParent
func digWasDissolved(children []*orders.Order) bool {
	open, superseded := compoundGenerations(children)
	return superseded && len(open) == 0
}

// configFailedLeg returns the first leg of chapter that failed on
// CONFIGURATION, or nil. It is the one carve-out from gate 1: everything else a
// leg can die of is congestion and the demand re-plans, but a node nobody
// configured is a person's to fix and the demand has to say so and stop. The
// disposition hands it the chapter that closed (closingChapter).
func configFailedLeg(chapter []*orders.Order) *orders.Order {
	for _, c := range chapter {
		if c.Status == StatusFailed && dplan.IsConfigFailure(c.ErrorDetail) {
			return c
		}
	}
	return nil
}

// closingChapter is the chapter a disposition closes: the legs of the dig's
// newest plan. The config carve-out reads it rather than the open set, since a
// sibling cancelled behind a config-failed leg puts that leg in the closed
// half and the demand would re-plan a dig no re-plan can build. A plan's legs
// are numbered from 1 (planUnbury) and issued together, after the chapter they
// replace closed, so the newest plan starts at the newest leg numbered 1;
// children with no leg 1 are read as the open set.
// PIN: TestCompoundGenerations_ALaterMarkerHidesAConfigFailedLeg
func closingChapter(children, open []*orders.Order) []*orders.Order {
	var start *orders.Order
	for _, c := range children {
		if c.Sequence == 1 && (start == nil || c.ID > start.ID) {
			start = c
		}
	}
	if start == nil {
		return open
	}
	var chapter []*orders.Order
	for _, c := range children {
		if c.ID >= start.ID {
			chapter = append(chapter, c)
		}
	}
	return chapter
}

// chapterEndedInFailure reports whether the chapter that just closed closed
// because a leg ended it (it failed, or was cancelled without the chapter-end
// marker) rather than because its plan went stale. It picks the words the
// demand is re-queued with and nothing else: both endings share one path. It
// reads the newest child that ended a chapter; with none, a leg cancelled
// without the marker ended it, which is a leg's ending too.
// PIN: TestRestartRow_NamesTheLegThatEndedTheChapter
func chapterEndedInFailure(children []*orders.Order) bool {
	var newest *orders.Order
	for _, c := range children {
		if !endsItsChapter(c) {
			continue
		}
		if newest == nil || c.ID > newest.ID {
			newest = c
		}
	}
	if newest == nil {
		return true
	}
	// ONLY THE STALE-PLAN MARKER GETS THE STALE-PLAN WORDS. Everything else that
	// ends a chapter — a failed leg, a swept one, a leg cancelled under gate 1's
	// own marker — is a leg that stopped, and the demand should be told that
	// rather than told its plan aged out.
	return !(newest.Status == StatusCancelled && newest.ErrorDetail == reshuffleDissolveDetail)
}

// legFailedDemandDetail is the demand's restart row when a leg ended its
// chapter: the leg-failed sentence naming the leg and its reason ("reshuffle
// dissolved: dig leg 3201 failed (RDS error 60009: …); the demand re-plans").
// The parent's row only: the siblings keep the bare marker, which
// IsChapterEndCancel and soakstat match exactly. The leg named is the newest
// child whose own end closed a chapter (failed not on configuration, or
// cancelled without a marker, "was cancelled"); none gives the bare sentence.
// PIN: TestLegFailedDemandDetail
func legFailedDemandDetail(children []*orders.Order) string {
	var dead *orders.Order
	for _, c := range children {
		ended := (c.Status == StatusFailed && !dplan.IsConfigFailure(c.ErrorDetail)) ||
			(c.Status == StatusCancelled && !IsChapterEndCancel(c.ErrorDetail))
		if ended && (dead == nil || c.ID > dead.ID) {
			dead = c
		}
	}
	if dead == nil {
		return reshuffleLegFailedDetail
	}
	verb := "failed"
	if dead.Status == StatusCancelled {
		verb = "was cancelled"
	}
	return fmt.Sprintf("reshuffle dissolved: dig leg %d %s%s; the demand re-plans", dead.ID, verb, deadLegWhy(dead))
}

// CreateCompoundOrder creates a parent order with child orders for a reshuffle
// plan: the children in one transaction (writeCompoundChildren), holding no
// bin claim (a leg claims its bin in its hand), then the parent into
// reshuffling (lifecycle.BeginReshuffle), except a gate-staged parent, which
// keeps staged, and a live one the transition refuses, which keeps its dig. The
// children go first so a refused claim never leaves a childless parent in
// reshuffling, outside the acquiring set. A parent that has ended gets no dig:
// the write reads it under a row lock (store.OpenCompoundTx) and returns
// store.ErrParentGone, and callers release the lane they took in its name. A
// home clear issues its parent and legs through its own doors (clear_home.go).
// PIN: TestCompoundDig_ParentCancelledBeforeTheWrite
func (d *Dispatcher) CreateCompoundOrder(parentOrder *orders.Order, plan *ReshufflePlan) error {
	return d.createCompoundOrder(parentOrder, plan, nil, nil)
}

// createDigCompound is the planning service's door onto createCompoundOrder: a
// dig planned for a buried bin, its lane taken with its legs.
func (d *Dispatcher) createDigCompound(parentOrder *orders.Order, plan *ReshufflePlan, dig *digLaneTake) error {
	return d.createCompoundOrder(parentOrder, plan, nil, dig)
}

// createCompoundOrder is CreateCompoundOrder with two more inputs. legsWritten,
// when not nil, runs once the legs exist and before the parent's status moves.
// A demand that records why it waits for its own dig records it there, so the
// wait is on the row while the order is still acquiring, and only once the dig
// is real: a refusal of the legs writes nothing.
//
// dig, when not nil, is the dig's lane, taken in the transaction that writes the
// legs (digLaneTake): every production dig passes one. A lane another holder
// owns refuses the whole dig — nothing is written and nothing is held — and the
// error carries reservations.ErrReservationConflict (digLaneRefused).
func (d *Dispatcher) createCompoundOrder(parentOrder *orders.Order, plan *ReshufflePlan, legsWritten func(), dig *digLaneTake) error {
	if err := d.writeCompoundChildren(parentOrder, plan, dig.inTx(parentOrder.ID, plan.Fit)); err != nil {
		return err
	}
	if d.compoundWrittenHook != nil {
		d.compoundWrittenHook(parentOrder.ID)
	}
	if legsWritten != nil {
		legsWritten()
	}
	// A gate-staged parent keeps `staged`: its robot stands at a lane's mark with
	// a bin, and its plan is only preceded by a dig chapter, resumed by the
	// splice-append, so no transition is taken (staged to reshuffling is none).
	// It is a parent because it has children, through this one creation door.
	// PIN: TestStagedParent_DissolverNotRefused
	if IsGateStaged(parentOrder) {
		d.setQueueReason(parentOrder, protocol.QueueStorageRearranging, CauseStagedOwnDig,
			QueueParams{DigOrderID: parentOrder.ID})
		log.Printf("dispatch: order %d is standing at its mark and digging its own lane open "+
			"(%d steps) — it keeps `staged` and its lane lock; its tail is appended where it stands "+
			"when the chapter closes", parentOrder.ID, len(plan.Steps))
	} else if err := d.lifecycle.BeginReshuffle(parentOrder, reshuffleBeginDetail(plan)); err != nil {
		if gone := d.withdrawIfParentEnded(parentOrder); gone != nil {
			// The lane was committed with the legs; an ended parent holds nothing.
			if dig != nil {
				d.laneLock.Unlock(dig.laneID, parentOrder.ID)
			}
			return gone
		}
		// A live parent the transition refuses keeps its dig: one already
		// `reshuffling` taking a re-planned chapter, or a requester `in_transit`
		// whose own dig rescues it. The legs advance under its status.
		// PIN: TestWindow3_TheRequestersOwnMouthHoldDoesNotRefuseItsOwnRescue
		log.Printf("dispatch: compound %d keeps %s under its dig: %v", parentOrder.ID, parentOrder.Status, err)
	}
	return d.AdvanceCompoundOrder(parentOrder.ID)
}

// withdrawIfParentEnded is CreateCompoundOrder when the parent cannot be moved
// into `reshuffling` after the legs are written: if the parent has ended, the
// legs are withdrawn and the result is ErrParentGone; if it is live, nil.
//
// The parent ended in that window means a cancel landed between the commit and
// the transition. The write took the parent's row first, so a cancel's cascade
// lists these legs after they exist and cancels them too; the second cancel of
// a leg is a no-op. Withdrawing here as well covers an end that does not
// cascade. Nothing is advanced, and the caller stops.
func (d *Dispatcher) withdrawIfParentEnded(parent *orders.Order) error {
	fresh, err := d.db.GetOrder(parent.ID)
	if err != nil || !protocol.IsTerminal(fresh.Status) {
		return nil
	}
	children, lerr := d.db.ListChildOrders(parent.ID)
	if lerr != nil {
		log.Printf("dispatch: compound %d: list the legs to withdraw: %v", parent.ID, lerr)
	}
	for _, c := range children {
		d.lifecycle.CancelOrder(c, parent.Requester(), reshuffleWithdrawnDetail, CancelCause{})
	}
	log.Printf("dispatch: compound %d ended (%s) as its dig was written: legs withdrawn", parent.ID, fresh.Status)
	return &store.ParentGoneError{ParentID: parent.ID, Status: fresh.Status}
}

// reshuffleWithdrawnDetail is the cancel prose on a leg whose parent ended as
// the legs were written.
const reshuffleWithdrawnDetail = "reshuffle withdrawn: the parent ended as its dig was written"

// firstLaneName resolves a readable name for the first of a compound's held
// lanes, for a queue sentence. Empty when there are none or the read fails — a
// sentence with no lane is less specific, and inventing one is worse.
func (d *Dispatcher) firstLaneName(laneIDs []int64) string {
	for _, id := range laneIDs {
		if lane, err := d.db.GetNode(id); err == nil && lane != nil {
			return lane.Name
		}
	}
	return ""
}

// hasOpenDigChapter reports whether an order has a dig chapter still running —
// any non-terminal child: a parent is anything with children, asked about the
// live half.
//
// FAIL CLOSED: an unreadable child set answers YES. Every caller uses it to
// decide whether to hold off doing something to a parent mid-excavation, and
// doing that thing on a read that did not answer is the direction that breaks.
func (d *Dispatcher) hasOpenDigChapter(orderID int64) bool {
	children, err := d.db.ListChildOrders(orderID)
	if err != nil {
		log.Printf("dispatch: could not read order %d's children while asking whether its chapter is "+
			"open: %v (assuming it is)", orderID, err)
		return true
	}
	for _, c := range children {
		if !protocol.IsTerminal(c.Status) {
			return true
		}
	}
	return false
}

// reshuffleBeginDetail is the history line a compound parent carries into
// `reshuffling`. Two shapes, because there are now two kinds of dig: one that
// exists to reach a BIN, and one that exists to reach a SLOT (the staged-order lane
// clear's, whose plan carries no target bin — see ReshufflePlan.TargetBin).
//
// It is a function rather than an inline Sprintf because the inline form
// dereferenced plan.TargetBin unconditionally, which is a nil panic the moment a
// second kind of plan exists. The nil arm is the reason this is here.
func reshuffleBeginDetail(plan *ReshufflePlan) string {
	if plan.TargetBin == nil {
		return fmt.Sprintf("reshuffling: %d steps to clear the path to %s",
			len(plan.Steps), nodeName(plan.TargetSlot))
	}
	return fmt.Sprintf("reshuffling: %d steps to unbury bin %d", len(plan.Steps), plan.TargetBin.ID)
}

// CreateCompoundChildrenOnly is gone: a dig's compound has one creation door.

// writeCompoundChildren issues the compound's legs from the plan on one
// transaction, with the dig's lane when lanes is set (store.OpenCompoundTx).
// Each leg is issued holding no bin row, its bin held by the parent's lane, and
// its ranked steal and parking pencil follow its row (store.HoldLegTx). It
// touches the parent's STATUS not at all — that is the caller's (see
// CreateCompoundOrder).
func (d *Dispatcher) writeCompoundChildren(parentOrder *orders.Order, plan *ReshufflePlan, lanes *store.CompoundLanes) error {
	tx, err := d.db.Begin()
	if err != nil {
		return fmt.Errorf("begin the dig's issue: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	displaced, stolen, err := d.issueLegsTx(tx, parentOrder, plan, lanes)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		// A PENCIL REFUSED IS A SHORT WALK. The slot the walk found for a blocker
		// was taken between the walk and the issue (a store, another dig), so the
		// dig does not start and nothing was written: the same no-shuffle-slot
		// wait both doors already answer.
		var taken *store.ParkingTakenError
		if errors.As(err, &taken) {
			blockers := 0
			for _, s := range plan.Steps {
				if s.Park != nil {
					blockers++
				}
			}
			return &dplan.DigShortError{Blockers: blockers, Walk: fmt.Errorf("%w: %v", ErrNoShuffleSlot, err)}
		}
		// %w, not %v: store.BlockerClaimedError has to survive this wrap for the
		// planners to tell a congestion refusal from a fault.
		return fmt.Errorf("create compound children: %w", err)
	}
	// AFTER THE COMMIT, and only after it: a displaced order is a consequence of
	// a steal that happened, and the log of a steal that rolled back would count
	// a theft that never was.
	store.LogSteals(stolen)
	d.failDisplacedForCart(displaced)
	d.markLegsWaitingTheirTurn(parentOrder, plan)
	return nil
}

// issueLegsTx is writeCompoundChildren's transaction: the compound opened, then
// each leg issued and its own acts after its row.
func (d *Dispatcher) issueLegsTx(tx *sql.Tx, parentOrder *orders.Order, plan *ReshufflePlan, lanes *store.CompoundLanes) ([]store.DisplacedForCart, store.Steals, error) {
	if err := store.OpenCompoundTx(tx, parentOrder.ID, lanes); err != nil {
		return nil, nil, err
	}
	var displaced []store.DisplacedForCart
	var stolen store.Steals
	for _, step := range plan.Steps {
		leg, _, err := issue(tx, d.legNeed(parentOrder, step), dplan.Plan{})
		if err != nil {
			return nil, nil, fmt.Errorf("issue the leg at sequence %d: %w", step.Sequence, err)
		}
		cc := store.CompoundChild{Order: leg}
		if step.Park != nil {
			cc.Park, cc.ParkByRank, cc.ParkNamed = step.Park.ID, step.ParkByRank, parentOrder.ID
			cc.ParkNote = store.HolderNote{
				Reason: FormatQueueSentence(protocol.QueueWaitingForSlot, QueueParams{TakenByOrderID: parentOrder.ID}),
				Code:   protocol.QueueWaitingForSlot,
				Cause:  string(CauseSlotTaken),
				Actor:  "dispatcher",
			}
		}
		byHand, took, err := store.HoldLegTx(tx, cc)
		if err != nil {
			return nil, nil, err
		}
		displaced, stolen = append(displaced, byHand...), append(stolen, took...)
	}
	return displaced, stolen, nil
}

// legNeed is one dig leg as its issue writes it: a move of the step's bin, for
// its parent, at its turn (Leg), holding no bin row.
func (d *Dispatcher) legNeed(parentOrder *orders.Order, step ReshuffleStep) Need {
	// The payload the leg moves, read off the bin it names: the dispatcher picks
	// the robot's bin-task sequence from PayloadCode. A missing bin loses only
	// the label, not the leg.
	var payloadCode string
	if bin, err := d.db.GetBin(step.BinID); err != nil {
		log.Printf("dispatch: compound child for bin %d: cannot read payload code: %v", step.BinID, err)
	} else if bin != nil {
		payloadCode = bin.PayloadCode
	}
	need := Need{
		Type: OrderTypeMove,
		// A minted identity, like every other order's: a name built from the
		// parent's repeats on a re-plan. Children are found by parent_order_id and
		// ordered by sequence; the fleet gets it as an opaque ExternalID.
		Ref:         uuid.New().String(),
		Station:     parentOrder.StationUID,
		RequestedBy: parentOrder.RequestedBy,
		// The station has no row for a leg, so the leg is station-unaware: nothing
		// goes under its UUID, and the station hears the dig from its own order. The
		// retrieve leg, which brings the station's bin to the parent's delivery,
		// speaks as the station's order (materialNotice, ResolveLandingAddress); a
		// blocker leg tells no station anything.
		// PIN: TestDigLegNotices_TheRetrieveLegSpeaksAsTheStationsOrder
		StationKnows: false,
		Projects:     legProjects(parentOrder, step),
		Desc:         fmt.Sprintf("reshuffle %s: bin %d", step.StepType, step.BinID),
		PayloadCode:  payloadCode,
		// The source intent is the move's, local by name: the leg names its bin, and
		// children never reach the finder (TestCompoundChild_StaysOutOfTheSourceFinder).
		// It inherits the parent's origin and class, stamped forward at issue: a dig
		// move is part of the cost of the parent's demand.
		OriginID:    parentOrder.OriginID,
		OriginClass: parentOrder.OriginClass,
		Leg:         &Leg{Parent: parentOrder.ID, Sequence: step.Sequence, Bin: step.BinID},
	}
	if step.FromNode != nil {
		need.Source = step.FromNode.Name
	}
	if step.ToNode != nil {
		need.Delivery = step.ToNode.Name
	}
	// A simple retrieve's reshuffle emits a retrieve step with no ToNode, landing
	// at the parent's DeliveryNode. PlanReshuffleUnburyOnly (complex) emits none:
	// the complex parent runs its own pickup, and its DeliveryNode is its last
	// step's node, the wrong destination for an unbury step.
	if step.StepType == protocol.StepRetrieve && need.Delivery == "" {
		need.Delivery = parentOrder.DeliveryNode
	}
	return need
}

// legProjects is the station a dig leg's material notices go to: its parent's
// requester for the retrieve, the leg that brings the station's own bin (the
// plan's target, to the parent's delivery: PlanReshuffle), and nobody for an
// unbury, which only moves a blocker out of the way (planUnbury). The step type
// is the plan's own fact about the leg, read where the leg is born.
func legProjects(parentOrder *orders.Order, step ReshuffleStep) string {
	if step.StepType != protocol.StepRetrieve {
		return ""
	}
	return parentOrder.Requester()
}

// markLegsWaitingTheirTurn writes the turn wait on every leg after the first:
// pending behind an earlier sibling, which the chapter's advance releases.
// Leg 968 of the 10-09 demo waited that way with nothing on its row, and the
// cause sweep, reading queued orders only, did not see it. One UPDATE per dig
// birth. The first leg is advanced at once and writes its own wait if held.
func (d *Dispatcher) markLegsWaitingTheirTurn(parent *orders.Order, plan *ReshufflePlan) {
	if len(plan.Steps) < 2 {
		return
	}
	first := plan.Steps[0].Sequence
	for _, s := range plan.Steps {
		if s.Sequence < first {
			first = s.Sequence
		}
	}
	lane := ""
	if plan.Fit != nil {
		lane = plan.Fit.Lane
	}
	reason := FormatQueueSentence(protocol.QueueStorageRearranging, QueueParams{Lane: lane, DigOrderID: parent.ID})
	if err := d.db.MarkCompoundLegsWaiting(parent.ID, first, reason, string(protocol.QueueStorageRearranging),
		string(CauseDigLegTurn)); err != nil {
		log.Printf("dispatch: dig %d: write the turn wait on its later legs: %v", parent.ID, err)
	}
}

// failDisplacedForCart ends the orders for one cart whose cart this dig took.
// It is a failure, not a wait: the steal has committed (the bin's reservation
// book was re-written to the dig's leg), the order still names that bin, and
// nothing re-acquires a bin for an order that already names one, so a live
// order would wait with no releaser. Un-pointing it would substitute a bin a
// person named. Best-effort per order: one unreadable or already terminal is
// logged and skipped, and the dig is not failed for it.
func (d *Dispatcher) failDisplacedForCart(displaced []store.DisplacedForCart) {
	for _, v := range displaced {
		ord, err := d.db.GetOrder(v.OrderID)
		if err != nil || ord == nil {
			log.Printf("dispatch: dig %d took bin %d from order %d, an order for it, and that order "+
				"could not be read back to end it (%v) — it is pointing at a bin it does not hold",
				v.DigID, v.BinID, v.OrderID, err)
			continue
		}
		if protocol.IsTerminal(ord.Status) {
			continue
		}
		where := v.ParkedAt
		if where == "" {
			where = "a shuffle slot in the same group"
		}
		detail := fmt.Sprintf("a dig (order %d) had to move bin %d out of its way and parked it at %s. "+
			"This order is for that bin, so it is not re-aimed at a different "+
			"one — re-issue it against the bin's new position", v.DigID, v.BinID, where)
		if fErr := d.lifecycle.FailWithRef(ord, ord.Requester(),
			string(protocol.TermBinDugAway), detail, protocol.TermRef{Node: where}); fErr != nil {
			log.Printf("dispatch: could not fail order %d, an order for its bin, after dig %d took bin %d (%v)",
				v.OrderID, v.DigID, v.BinID, fErr)
		}
	}
}

// AdvanceCompoundOrder dispatches the next child of a compound not yet handed to
// the fleet (GetNextChildOrder: orders.AwaitingFleetSQL, not `pending`).
func (d *Dispatcher) AdvanceCompoundOrder(parentOrderID int64) error {
	return d.advanceCompound(parentOrderID, nil)
}

// advanceCompound is AdvanceCompoundOrder reporting, through dispatched (nil
// for a caller that does not ask), whether THIS call handed a leg to the
// fleet. A lost status CAS, a refusal, a hold and a chapter end all leave it
// false. The floor asks (redriveHeldCompoundLegs): it records a held leg as
// its own release only when its own call dispatched one, and order 263 lost
// the CAS and was recorded anyway (DECISIONS D27 F2).
func (d *Dispatcher) advanceCompound(parentOrderID int64, dispatched *bool) error {
	// No sibling-in-flight guard: exactly-once dispatch per child is keyed on the
	// child's own VendorOrderID below (fireCompleted re-enters this function), and
	// one-at-a-time is replaced by the lane gate: a child waits for its lane to be
	// empty, not for siblings to finish, so several legs are in flight, one inside.
	// PIN: TestCompound_TwoChildrenInFlightAtOnce
	next, err := d.db.GetNextChildOrder(parentOrderID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		// A DB error is not "no more pending children": bail without transitioning
		// the parent or releasing the lane, so the next event retries rather than
		// finishing a parent whose legs are still queued.
		// PIN: TestAdvanceCompoundOrder_SurfacesDBError
		log.Printf("dispatch: get next child for compound %d: %v", parentOrderID, err)
		return err
	}
	if err != nil {
		// sql.ErrNoRows — no child still awaits the fleet. Everything from here is the
		// chapter-close half of this function and lives in
		// advanceCompoundChapterEnd: it shares no local with the dispatch half
		// below and reads only parentOrderID.
		return d.advanceCompoundChapterEnd(parentOrderID)
	}

	// A terminal parent's leg is not sent: the cascade's own tail runs here,
	// cancelling every live leg and releasing their claims and the parent's lanes.
	// PIN: TestCompoundDig_AdvanceSendsNoLegOfAnEndedParent
	if parent, perr := d.db.GetOrder(parentOrderID); perr == nil && protocol.IsTerminal(parent.Status) {
		log.Printf("dispatch: compound %d is %s: leg %d is not dispatched, its legs are cancelled",
			parentOrderID, parent.Status, next.ID)
		d.cancelCompoundChildren(parent, parent.Requester(), fmt.Sprintf("parent order %s", parent.Status),
			CancelCause{}, d.digLanesHeld(parent.ID))
		return nil
	}

	// A missing delivery node is a shape for a compound child: an unbury leg
	// ships unsealed, dwells in the lane it digs, and Core chooses the blocker's
	// destination at release (awaitsReleaseTimeDestination); the dwell plan fails
	// with ErrNoDwellSlot when it has nowhere to stand. A missing pickup is a
	// fault (emptyPickupDetail), ended through the failure door.
	if next.SourceNode == "" {
		detail, err := d.emptyPickupDetail(next)
		if err != nil {
			log.Printf("dispatch: compound %d child %d — has no pickup, and its bin's slot could not be read: "+
				"%v (holding the child)", parentOrderID, next.ID, err)
			d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{})
			return nil
		}
		return d.failLegThatCannotBeBuilt(parentOrderID, next, detail)
	}

	// The three-way split the reshuffle planners make (read_vs_missing.go) for
	// the two node reads a leg needs: a read that fails holds the leg unsent
	// (orders.AwaitingFleetSQL), so the next redrive or event brings it back,
	// rather than failing the dig and the demand behind it.
	// PIN: TestCompoundLeg_UnreadableNode_HoldsTheLegInsteadOfFailingIt
	sourceNode, err := d.db.GetNodeByDotName(next.SourceNode)
	if readFailed(err) {
		log.Printf("dispatch: compound %d child %d — could not read source node %q: %v (holding the child)",
			parentOrderID, next.ID, next.SourceNode, err)
		d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{})
		return nil
	}
	if err != nil || sourceNode == nil {
		return d.failLegThatCannotBeBuilt(parentOrderID, next, dplan.ConfigFailure("source node", next.SourceNode))
	}

	// No destination yet, no destination read: destNode stays nil, which admission
	// reads as "this move touches no lane here", the hand enters nothing for it,
	// and the sentences carry an empty name.
	var destNode *nodes.Node
	if next.DeliveryNode != "" {
		destNode, err = d.db.GetNodeByDotName(next.DeliveryNode)
		if readFailed(err) {
			log.Printf("dispatch: compound %d child %d — could not read delivery node %q: %v (holding the child)",
				parentOrderID, next.ID, next.DeliveryNode, err)
			d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{})
			return nil
		}
		if err != nil || destNode == nil {
			return d.failLegThatCannotBeBuilt(parentOrderID, next, dplan.ConfigFailure("delivery node", next.DeliveryNode))
		}
	}
	destName := ""
	if destNode != nil {
		destName = destNode.Name
	}

	// A home clear's partial move waits for the home to empty (clear_home.go):
	// held before any robot is sent until the stamped carrier is lifted, then
	// re-driven by RedriveVacateOnLift. A child with no stamp asks nothing.
	if d.clearDropHeld(next) {
		return nil
	}

	// May this move happen now: the whole admission question, per move, against a
	// lane other work may have changed (an unresolvable lane, a foreign dig on the
	// destination, an unreachable bin each hold the child). The leg's own
	// parent's dig admits it (ownsDig). Staying pending is a wait the sibling's
	// completion ends. No skip set: a compound leg asks every question.
	v, err := d.admit(admissionSituation{order: next, sourceNode: sourceNode, destNode: destNode})
	if err != nil {
		// Fail closed, and the cause goes on the row: an unreadable lane is a busy
		// lane, and an undetermined answer is Core declining, investigated apart from
		// a busy one.
		log.Printf("dispatch: admission for compound %d child %d: %v (holding the child)",
			parentOrderID, next.ID, err)
		d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseAdmissionError,
			QueueParams{Destination: destName})
		return nil
	}
	if !v.Admitted() {
		// A reachability refusal is not a wait but a stale plan: a bin landed in
		// front of this leg's pickup after the dig was planned, nothing in this
		// compound will move it, and the demand that would plan for it is this
		// compound's parent. So the disposition keys on whether anyone is coming for
		// the obstruction.
		if v.Cause() == CauseLaneTargetBuried {
			return d.handleStaleDigLeg(parentOrderID, next, sourceNode, v.Lane())
		}
		// Name the occupant, not only the cause: a sibling leg dwelling inside and a
		// complex order that entered before the dig (it takes no mouth row) are
		// opposite diagnoses. One read on a path that already refused; a failed read
		// prints nothing extra and changes nothing.
		occupantNote := ""
		if v.Cause() == CauseLaneOccupied {
			if sourceNode != nil && sourceNode.ParentID != nil {
				if occ, oerr := reservations.OccupantsOf(d.db.DB, *sourceNode.ParentID); oerr == nil {
					occupantNote = fmt.Sprintf(" occupants=%v", occ)
				}
			}
		}
		d.dbg("dispatch: compound %d child %d held at its lane (%s)%s",
			parentOrderID, next.ID, v.Cause(), occupantNote)
		// The wait goes on the row, beside the status, which stays `pending`: the leg
		// is re-drivable because it has no vendor order (orders.AwaitingFleetSQL).
		// Filed as a lane wait, naming the lane that refused (v.Lane()), not the
		// leg's destination. PIN: TestCompound_HeldLegSentence_NamesTheRefusingLane
		d.setQueueReason(next, protocol.QueueStorageRearranging, v.Cause(),
			QueueParams{Lane: v.Lane(), Payload: next.PayloadCode})
		return nil
	}

	// A HOME CLEAR'S TRADE LEG GOES WITH ITS PARTNER OR NOT AT ALL
	// (clear_home.go, tradePartnerReady): a partner that cannot be sent holds
	// this leg too, unlifted, with the partner's cause on its row.
	if !d.tradePartnerReady(next) {
		return nil
	}

	// Admitted — clear any cause a previous pass left, so the row does not keep
	// claiming a wait that has ended.
	d.setQueueReason(next, "", "", QueueParams{})

	// Exactly once per child: fireCompleted re-enters this function across one
	// sibling's lifecycle, so the child's VendorOrderID, re-read here, is the
	// durable witness that it was already handed to the fleet.
	// PIN: TestAdvanceCompound_RefusesASecondDispatchOfOneChild
	if fresh, rErr := d.db.GetOrder(next.ID); rErr != nil {
		log.Printf("dispatch: re-read child %d before dispatch: %v", next.ID, rErr)
		return rErr // fail closed: an unverifiable child is not dispatched
	} else if fresh.VendorOrderID != "" {
		log.Printf("dispatch: child order %d already dispatched as %s — refusing a second dispatch",
			next.ID, fresh.VendorOrderID)
		return nil
	}

	// Hold B, the leg's presence in the lanes it enters, is taken in its hand
	// with its bin claim and its ask (acquireHand), so a refused hand holds no
	// lane's occupancy.

	// The claim on this child is the hand's ask CAS: two callers can resolve the
	// same first leg (GetNextChildOrder), and one gets through; the loser gets
	// ConcurrentTransition and leaves holding nothing (parkLegOnFleetRefusal's
	// first arm), and the occupancy row stays the winner's.
	// PIN: TestAdvanceCompound_CASLoserDoesNotClearWinnersOccupancy
	log.Printf("dispatch: advancing compound order %d, step %d (seq %d)", parentOrderID, next.ID, next.Sequence)

	// Build a synthetic envelope for the child dispatch
	env := d.syntheticEnvelope(next.Requester())
	hand, herr := legHand(next)
	if herr != nil {
		return fmt.Errorf("compound %d: leg %d: %w", parentOrderID, next.ID, herr)
	}
	if err := d.dispatchToFleet(next, env, sourceNode, destNode, hand); err != nil {
		// Nowhere to stand is geometry, and it fails loud: a destination-deferred
		// leg's plan needs a lane and a slot in it to wait at, and without them no
		// wait ends, so it takes the config-fault disposition, naming the lane.
		if errors.Is(err, ErrNoDwellSlot) {
			return d.failLegThatCannotBeBuilt(parentOrderID, next, dplan.ConfigFailure("dwell slot", next.SourceNode))
		}
		var swf *StatusWriteFailed
		if errors.As(err, &swf) {
			// ITS PLAN OR ITS CLAIM COULD NOT BE WRITTEN, which is not the fleet
			// saying no: the fleet was never asked, and the hand rolled back whole,
			// so nothing is held. The leg rests `pending` under a read-failed cause
			// for the re-drive.
			log.Printf("dispatch: child order %d is not sent: %v", next.ID, err)
			d.setQueueReason(next, protocol.QueueWaitingForSlot, CauseReadFailed, QueueParams{Destination: destName})
			return nil
		}
		if ref, ok := AsHandRefusal(err); ok {
			// THE LEG'S BIN IS HELD OUTSIDE THE COMPOUND. Its hand rolled back, so it
			// rests `pending` holding nothing, under the blocker cause the birth would
			// have parked its parent under; the bin's own events re-drive it (the
			// holder's lift and arrival, or its end), as they re-drive the parent's
			// re-plan on the same refusal at birth.
			log.Printf("dispatch: compound %d child %d — its hand was refused: %v (holding the leg)",
				parentOrderID, next.ID, err)
			d.setQueueReason(next, ref.Code, ref.Cause, QueueParams{Payload: next.PayloadCode,
				HolderOrderID: promisedHolder(err)})
			return nil
		}
		d.parkLegOnFleetRefusal(parentOrderID, next, destNode, err)
		return nil
	}
	if dispatched != nil {
		*dispatched = true
	}
	// A home clear's trade leg is sent with its partner in this same call
	// (tradePartnerReady asked first); every other advance sends one leg.
	// PIN: TestCompoundPin_AdvanceSendsOneLegPerCall
	if holdsAfterLift(next) {
		return d.advanceCompound(parentOrderID, dispatched)
	}
	return nil
}

// failLegThatCannotBeBuilt ends a leg the advance cannot build, through the
// lifecycle's failure door, and sends nothing after it. The door's event
// reaches the engine's failure subscriber, which closes the rest of the
// chapter (HandleChildOrderFailure) and re-drives the parent off this
// goroutine; the chapter's end then fails the demand on a config failure
// (chapterStoppedShort) or returns it to be re-planned.
// PIN: TestCompound_DigThroughANamelessSlotInALane
func (d *Dispatcher) failLegThatCannotBeBuilt(parentOrderID int64, leg *orders.Order, detail string) error {
	code := protocol.TermInvalidNode
	if !dplan.IsConfigFailure(detail) {
		code = protocol.TermMissingSource
	}
	if err := d.lifecycle.Fail(leg, leg.Requester(), string(code), detail); err != nil {
		log.Printf("dispatch: compound %d: fail leg %d (%s): %v", parentOrderID, leg.ID, detail, err)
	}
	return nil
}

// emptyPickupDetail is the sentence a leg with no pickup ends with, by whether
// a re-plan could build it: a leg copies its pickup from its slot's name
// (legNeed), so a leg from a slot with no name is a configuration fault,
// named by the slot's id (dplan.ConfigFailureID); a leg that lost its pickup
// while its slot has a name keeps the congestion reading, "missing source
// node". An error is a read that did not answer; the caller holds the leg.
// PIN: TestCompound_AdvanceSkipsFailedChild_PrematureCompletion
func (d *Dispatcher) emptyPickupDetail(leg *orders.Order) (string, error) {
	const damaged = "missing source node"
	binID, err := leg.OnlyBin()
	if err != nil || binID == nil {
		return damaged, nil
	}
	bin, err := d.db.GetBin(*binID)
	if readFailed(err) {
		return "", err
	}
	if err != nil || bin == nil || bin.NodeID == nil {
		return damaged, nil
	}
	slot, err := d.db.GetNode(*bin.NodeID)
	if readFailed(err) {
		return "", err
	}
	if err != nil || slot == nil || slot.Name != "" {
		return damaged, nil
	}
	return (&NamelessSlotError{SlotID: slot.ID}).Error(), nil
}

// legHand is what a dig leg takes at its handover: the bin it moves, claimed
// through the compound's own claim (HandBin.DigLeg). A leg carrying no cart
// takes only its occupancy and status; a leg with several is refused
// (Order.OnlyBin): a dig leg moves one.
func legHand(leg *orders.Order) (Hand, error) {
	bin, err := leg.OnlyBin()
	if err != nil || bin == nil {
		return Hand{}, err
	}
	return Hand{Bins: []HandBin{{BinID: *bin, DigLeg: true}}}, nil
}

// advanceCompoundChapterEnd is the sql.ErrNoRows half of AdvanceCompoundOrder:
// no child is still awaiting the fleet (orders.AwaitingFleetSQL), so the
// question is whether this chapter is over and what that means for the
// parent, the lane and the dig.
func (d *Dispatcher) advanceCompoundChapterEnd(parentOrderID int64) error {
	// Not awaiting the fleet is not done: legs dispatched, in transit, staged or
	// delivered are in flight, and the parent is decided only when every child is
	// terminal. An unreadable child list is not an empty one (every gate below
	// reads nil as "nothing left"), so the error is returned and the next event
	// re-drives. PIN: TestAdvanceCompoundChapterEnd_UnreadableChildListDoesNotComplete
	children, listErr := d.db.ListChildOrders(parentOrderID)
	if listErr != nil {
		log.Printf("dispatch: list children for compound %d: %v", parentOrderID, listErr)
		return listErr
	}
	// Scoped to the open chapter: the current-state questions below (did
	// anything go wrong, is everything finished, which mode was planned) read the
	// generation still in play, not every child the parent has had; a superseded
	// generation's legs are cancelled on purpose. A skipped leg is a moot no-op.
	openChildren, _ := compoundGenerations(children)
	hasFailedOrCancelled := false
	allTerminal := true
	for _, c := range openChildren {
		if c.Status == StatusFailed || c.Status == StatusCancelled {
			hasFailedOrCancelled = true
		}
		if !protocol.IsTerminal(c.Status) {
			allTerminal = false
		}
	}

	// Load the parent. Unreadable: bail, since a nil parent would fall through
	// to the lane release on a read that did not happen. sql.ErrNoRows: proceed,
	// since the row is gone and erroring would hold its lanes forever.
	// PIN: TestAdvanceCompoundChapterEnd_MissingParentDoesNotWedge
	parent, pErr := d.db.GetOrder(parentOrderID)
	if pErr != nil && !errors.Is(pErr, sql.ErrNoRows) {
		log.Printf("dispatch: load parent compound order %d: %v", parentOrderID, pErr)
		return pErr
	}

	// SNAPSHOT THE LANES BEFORE ANY DISPOSITION RUNS. Two of the three below
	// terminalize the parent, and terminalizing deletes its reservations in the
	// same transaction — so a lane read after the disposition is a lane already
	// gone, and the dwellers behind it are never woken. One read here covers all
	// three arms; see unlockLaneForCompound.
	heldLanes := d.digLanesHeld(parentOrderID)

	// A HOME CLEAR'S PARENT DECIDES ITS OWN END (clear_home.go): it has no lane,
	// and a lost leg must never Restart it into the scanner's population.
	if parent != nil && IsClearParent(parent) {
		return d.clearChapterEnd(parent, children)
	}

	// The parent has already left `reshuffling` (cancelled, or a dissolve already
	// re-queued it), so this compound no longer speaks for it. A gate-staged
	// parent never entered `reshuffling`: it falls through to its own arm, or its
	// robot would stand at the mark forever.
	if parent != nil && parent.Status != StatusReshuffling && !IsGateStaged(parent) {
		d.dbg("dispatch: compound %d is finished with, its parent is %s — nothing to dispose of",
			parentOrderID, parent.Status)
		return nil
	}

	// One arm for every way a chapter stops short: a dissolved chapter and one a
	// leg ended both return the parent to the acquiring set (lifecycle.Restart,
	// for both kinds: a dissolved dig has not retrieved anything), and only the
	// words differ (chapterEndedInFailure). The config carve-out inside it is the
	// one path that still fails the demand.
	if digWasDissolved(children) || hasFailedOrCancelled {
		d.chapterStoppedShort(parentOrderID, parent, children, openChildren, hasFailedOrCancelled, allTerminal, heldLanes)
		return nil
	}

	// In-flight children remain. Wait for the next real completion or
	// failure event to call us back. CompleteCompound below would
	// otherwise transition the parent to Confirmed prematurely.
	if !allTerminal {
		return nil
	}

	// Sealedness: from here the question is whether the reshuffle is finished.
	// Every compound writes all its children in one transaction, so all-terminal
	// means finished today; an open compound (one move at a time) returns here,
	// before the lane handling, keeping its lane. Only a parent read and saying
	// open; nothing opens a compound yet.
	if parent != nil && parent.OpenForChildren {
		d.dbg("dispatch: compound %d has no children running but is still OPEN — not finishing it "+
			"(the dig continues; its lane stays held)", parentOrderID)
		return nil
	}

	// The chapter's close does not decide the lane: the dig row is the order's
	// until its bin has left the lane, and maybeReleaseDigOnLastBlockerOut, the
	// one decider (the release and its wake inside it), is asked after the
	// disposition, as the second of the two events that can arrive first. After,
	// because a staged parent's disposition is the tail append.

	// Every child terminal with none failed: the compound is complete. A
	// coordinated parent (it carries a step plan) still owes its own work, so
	// ResumeCompound moves it to pending and the engine's after queue runs its
	// acquire (the EventOrderResumed subscriber); a plain parent goes to
	// confirmed (CompleteCompound). The lane is the one decider's below.
	// PIN: TestAdvanceCompoundOrder_AllChildrenConfirmed_Completes
	if parent != nil {
		if IsGateStaged(parent) {
			// The second resume door: a gate-staged parent resumes by the tail append
			// where its robot stands, not ResumeCompound (staged to queued is illegal and
			// would leave the robot at its mark). The cause is cleared first: the
			// release can fail and write its own.
			d.setQueueReason(parent, "", "", QueueParams{})
			log.Printf("dispatch: order %d's own dig chapter is closed — its group's pass releases the "+
				"robot standing at its mark", parentOrderID)
			// THE PASS IS THE LANE'S ONE RELEASER. The tail was chosen before the
			// dig and the lane changed under it; the pass re-asks it as the lane
			// stands, with the group's other waiters. The lane's dig row is still
			// this order's (the decider runs below), which admits it first.
			// PIN: TestOwnDigClose_NoDoorHoldsTheGateLock
			d.EvaluateGroupReleases(d.laneWaitGroup(parent))
		} else if IsCoordinated(parent) {
			if err := d.lifecycle.ResumeCompound(parent); err != nil {
				log.Printf("dispatch: resume compound order %d: %v", parentOrderID, err)
			}
		} else {
			if err := d.lifecycle.CompleteCompound(parent); err != nil {
				log.Printf("dispatch: confirm compound order %d: %v", parentOrderID, err)
			}
			if err := d.db.CompleteOrder(parentOrderID); err != nil {
				log.Printf("dispatch: complete compound order %d: %v", parentOrderID, err)
			}
		}
	}

	// The lock is not released here: a coordinated parent is the ordinary case,
	// and maybeReleaseDigOnLastBlockerOut, after the disposition, decides the
	// lane (a staged parent's disposition is the tail append).
	for _, laneID := range heldLanes {
		d.maybeReleaseDigOnLastBlockerOut(laneID)
	}
	return nil
}

// parkLegOnFleetRefusal is a dig leg's disposition when the fleet will not
// take it: a wait with a cause, as every other congestion, not a failure that
// would cascade to the demand. It goes through the plain path's door
// (DemoteAfterFleetRefusal) under fleet_unavailable, and the leg is re-driven
// unsent through orders.AwaitingFleetSQL (GetNextChildOrder,
// RedriveHeldCompoundLegs); commitToFleet already released its occupancy. A
// quiet lane with no sibling in flight has no floor to re-ask it.
// PIN: TestCompound_FleetRefusalParksTheLegAndKeepsTheDemand
func (d *Dispatcher) parkLegOnFleetRefusal(parentOrderID int64, leg *orders.Order, destNode *nodes.Node, cause error) {
	// A LOST CAS OR A REFUSED PLAN WRITE OWNS NOTHING (MovedUnderThePass): another
	// caller won the leg, or it was cancelled or re-planned since the pass read
	// it, and a status or cause written here would land on a row that moved on.
	// The occupancy release in commitToFleet holds the same rule. It is ahead of
	// the trade arm, so a moved leg never ends a trade.
	// PIN: TestMovedUnderThePass
	if MovedUnderThePass(cause) {
		log.Printf("dispatch: compound %d child %d — moved under its fleet handover: %v (leaving it alone)",
			parentOrderID, leg.ID, cause)
		return
	}

	// A HOME CLEAR'S TRADE LEG REFUSED AFTER ITS PARTNER WAS SENT IS A DEATH
	// (clear_home.go, tradeSecondLegRefused): the partner's robot would stand
	// under its lifted bin for a lift nobody is coming to make. Every other leg,
	// and the first trade leg sent, takes the demote below.
	if d.tradeSecondLegRefused(parentOrderID, leg, cause) {
		return
	}

	log.Printf("dispatch: compound %d child %d — the fleet refused the create: %v (parking the leg; "+
		"the dig waits and the demand survives)", parentOrderID, leg.ID, cause)

	dest := ""
	if destNode != nil {
		dest = destNode.Name
	}
	// Through the one door: it releases the leg's claims, and its lane clause
	// asks laneOwnerFor, because a leg's mouth rows are its parent's (one chapter
	// holds one corridor), so nothing of the dig's lane is released here.
	d.DemoteAfterFleetRefusal(leg, cause, protocol.QueueFleetUnavailable, CauseFleetRefusedCreate,
		QueueParams{Destination: dest})
}

// handleStaleDigLeg disposes of a dig leg refused on REACHABILITY, and the
// disposition turns on one question: is anyone coming for the bin in the way?
//
//   - SOMEONE IS. The obstruction carries a hard claim, so a robot is en route to
//     it and the lane frees itself. Hold the leg exactly as any other lane wait is
//     held; the lane-clearing redrive re-admits it when the bin leaves. Dissolving
//     here would thrash — re-planning a dig for a bin that is seconds from gone.
//   - NOBODY IS. Nothing in flight will move it, and this compound's plan does not
//     contain it, because the plan was written before it landed. The leg cannot
//     clear. DISSOLVE: abandon the dig, keep the demand, and let the scanner plan
//     the dig the lane now actually needs.
//
// Dissolve is never triggered BY a claim — only by the absence of anyone coming.
//
// UNREADABLE COUNTS AS "someone is coming". A dissolve throws away a plan and
// re-plans; doing that on a read that failed would turn a database hiccup into
// churn across every held leg at once. Holding costs one redrive.
func (d *Dispatcher) handleStaleDigLeg(parentOrderID int64, leg *orders.Order, sourceNode *nodes.Node, lane string) error {
	// The sentence names the refusal, which is on the source side: the leg's
	// pickup is behind something, so it reads as rearranging the lane admission
	// refused on (GateVerdict.Lane), or as the carts in front leaving when that
	// lane is its group's only storage (buriedIn), not as a slot at a destination
	// a dwelling leg does not have yet. A verdict with no lane says "storage".
	claimed, err := d.obstructionIsSpokenFor(leg, sourceNode)
	if err != nil {
		log.Printf("dispatch: compound %d child %d is walled and its obstruction could not be read: %v "+
			"(holding the leg; a dissolve on an unreadable lane would re-plan on a hiccup)",
			parentOrderID, leg.ID, err)
		d.setQueueReason(leg, protocol.QueueStorageRearranging, CauseAdmissionError,
			QueueParams{Lane: lane})
		return nil
	}
	if claimed {
		d.dbg("dispatch: compound %d child %d is walled by a bin another order has claimed — holding "+
			"(the robot carrying it out is what clears this)", parentOrderID, leg.ID)
		d.setQueueReason(leg, protocol.QueueStorageRearranging, CauseLaneTargetBuried,
			buriedIn(d.db, QueueParams{Lane: lane}))
		return nil
	}
	return d.dissolveCompound(parentOrderID, fmt.Sprintf(
		"child %d is walled by a bin no order is coming for", leg.ID))
}

// obstructionIsSpokenFor reports whether any bin in front of this leg's pickup
// is hard-claimed by a live order, enough for the lane to change on its own.
// It is a disposition, not the admission verdict: it reads the primitives
// admission's reachability arm reads (pickupSlotNow, findBuriedBlockers), so
// it judges the set that refused, and asks blockersSpokenFor. A claim is
// somebody coming only while its holder is alive; it is not owner-scoped, since
// a dig's legs claim the bins in front of each other and a live sibling
// carrying a blocker out is a releaser.
// PIN: TestDig_BlockerHardClaimed_Parks
func (d *Dispatcher) obstructionIsSpokenFor(leg *orders.Order, sourceNode *nodes.Node) (bool, error) {
	if sourceNode == nil {
		return false, fmt.Errorf("stale-dig disposition: leg %d has no source node", leg.ID)
	}
	lane, err := d.db.LaneOf(sourceNode)
	if err != nil {
		return false, fmt.Errorf("stale-dig disposition: resolve lane for node %d: %w", sourceNode.ID, err)
	}
	if lane == nil {
		// The refusal named reachability, so the pickup was in a lane a moment ago.
		// It is not now, which is a state nothing here can judge — hold.
		return false, fmt.Errorf("stale-dig disposition: node %s is no longer in a lane", sourceNode.Name)
	}
	target, _, err := d.pickupSlotNow(leg, lane)
	if err != nil {
		return false, fmt.Errorf("stale-dig disposition: pickup slot for leg %d: %w", leg.ID, err)
	}
	blockers, err := findBuriedBlockers(d.db, target.ID)
	if err != nil {
		return false, fmt.Errorf("stale-dig disposition: blockers in front of slot %d: %w", target.ID, err)
	}
	spoken, err := d.blockersSpokenFor(blockers)
	if err != nil {
		return false, fmt.Errorf("stale-dig disposition: %w", err)
	}
	return spoken, nil
}

// blockersSpokenFor is the one spelling of "is somebody coming for these
// bins", for the stale-dig disposition and the gate's dig summons. Hard claims
// only (claimed_by is written in the hand, just before the fleet call; a soft
// reservation is a plan), and the claimant must be alive: non-terminal, and
// advancing inside claimantStallWindow or waiting its turn at the lane's
// waiting spot (claimantWaitsItsTurn). Not owner-scoped. A definite yes
// outranks an unreadable row (one live claimant is enough); only when none is
// live does an unreadable row decide, and it decides hold.
// PIN: TestAcceptanceDig_TellsASlowClaimantFromAStoppedOne
func (d *Dispatcher) blockersSpokenFor(blockers []reshuffleBlocker) (bool, error) {
	var readErr error
	for _, b := range blockers {
		if b.bin.ClaimedBy == nil {
			continue
		}
		live, err := d.claimantIsMoving(*b.bin.ClaimedBy)
		if err != nil {
			readErr = fmt.Errorf("liveness of claimant %d on bin %d: %w",
				*b.bin.ClaimedBy, b.bin.ID, err)
			continue
		}
		if live {
			d.dbg("dig liveness: bin %d is claimed by order %d, which is moving — somebody IS coming",
				b.bin.ID, *b.bin.ClaimedBy)
			return true, nil
		}
		d.dbg("dig liveness: bin %d is claimed by order %d, which is not moving — that claim is not "+
			"a releaser", b.bin.ID, *b.bin.ClaimedBy)
	}
	if readErr != nil {
		return false, readErr
	}
	return false, nil
}

// claimantStallWindow is how long an order may hold a hard claim without
// moving before the claim stops counting as a robot on its way: three floor
// ticks, since one cannot tell "between passes" from "stopped". A robot on a
// legitimate mid-order wait can sit longer (fleet waits run to minutes); the
// cost is bounded, since it decides only wait against re-plan of our own dig.
const claimantStallWindow = 3 * 60 * time.Second

// claimantIsMoving reports whether the order holding a hard claim is still a
// releaser: non-terminal, and having advanced inside the stall window or
// waiting its turn at its lane's waiting spot (claimantWaitsItsTurn).
// PIN: TestAcceptanceDig_AStagedClaimantPastTheStallWindowIsComing
//
// A missing order is NOT moving. A claim whose owner no longer exists is a row
// nothing will ever clear, which is the strongest form of the thing this looks
// for rather than an unreadable state — so it takes the definite answer, not the
// error arm.
func (d *Dispatcher) claimantIsMoving(claimantID int64) (bool, error) {
	claimant, err := d.db.GetOrder(claimantID)
	if err != nil {
		return false, err
	}
	if claimant == nil {
		return false, nil
	}
	if protocol.IsTerminal(claimant.Status) {
		return false, nil
	}
	if claimantWaitsItsTurn(claimant) {
		return true, nil
	}
	return clock.Now().UTC().Sub(claimant.UpdatedAt.UTC()) < claimantStallWindow, nil
}

// claimantStopped reports the population that is a person's job: the order
// holding a hard claim has stopped without terminating, and how long it has
// stood, which the alarm carries. It is not claimantIsMoving inverted: that
// answers no for a stalled order, a terminal one not yet swept
// (ReleaseOrphanedClaims sweeps those) and an unreadable one, and only the
// first is anybody's job. It uses claimantStallWindow, so it can name a
// healthy order on a long station wait; the alarm carries the order id and the
// elapsed time. A claimant waiting its turn at the lane's waiting spot
// (claimantWaitsItsTurn) is not stopped, however long it has stood. A claim
// whose order row is missing answers false.
// PIN: TestSummonOwnDigs_StoppedBlockerNamesTheOrderAndCallsAHuman
func (d *Dispatcher) claimantStopped(claimantID int64) (bool, time.Duration, error) {
	claimant, err := d.db.GetOrder(claimantID)
	if err != nil {
		return false, 0, err
	}
	if claimant == nil || protocol.IsTerminal(claimant.Status) || claimantWaitsItsTurn(claimant) {
		return false, 0, nil
	}
	still := clock.Now().UTC().Sub(claimant.UpdatedAt.UTC())
	return still >= claimantStallWindow, still, nil
}

// claimantWaitsItsTurn is the one spelling, for the dig proposal and the
// stopped-blocker alarm, of a claimant that is coming for its cart however long
// it has stood: a robot staged at its lane's waiting spot (IsGateStaged), waiting
// for the lane's pass to let it in. Its row does not advance while it waits, so
// the stall window would read it as stopped.
// PIN: TestAcceptanceDig_AStagedClaimantPastTheStallWindowIsComing
func claimantWaitsItsTurn(claimant *orders.Order) bool {
	return IsGateStaged(claimant)
}

// beginDissolve claims the right to decide parentID's dissolve, or reports that
// another pass holds it. endDissolve gives it back. See dissolveCompound.
func (d *Dispatcher) beginDissolve(parentID int64) bool {
	d.dissolveMu.Lock()
	defer d.dissolveMu.Unlock()
	if d.dissolving[parentID] {
		return false
	}
	if d.dissolving == nil {
		d.dissolving = map[int64]bool{}
	}
	d.dissolving[parentID] = true
	return true
}

func (d *Dispatcher) endDissolve(parentID int64) {
	d.dissolveMu.Lock()
	defer d.dissolveMu.Unlock()
	delete(d.dissolving, parentID)
}

// splitLiftedLegs sorts a chapter's live legs into the ones a door may cancel
// and the ones whose bin has left its pickup (domain.Trip.Left), which no door
// cancels: carried (cancelling leaves the bin on the robot with nowhere to go;
// dispatched is not preempted) or set down (the work is done, and Core
// confirms a dig leg after its delivered write). The bins are asked, not the
// status, since a landed leg can still read in_transit. Every door that
// closes a dig's chapter by cancelling its legs asks here. Statements:
// store.DB.OrderTrips's one; an error means unknown (unreadableSplit).
// PIN: TestDeliveredLeg_FourLegDigClosedAsLeg2SetsDown
func (d *Dispatcher) splitLiftedLegs(live []*orders.Order) (cancel, kept []*orders.Order, trips map[int64]domain.Trip, err error) {
	if len(live) == 0 {
		return nil, nil, nil, nil
	}
	trips, err = d.db.OrderTrips(live)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, leg := range live {
		if trips[leg.ID].Left() {
			kept = append(kept, leg)
		} else {
			cancel = append(cancel, leg)
		}
	}
	return cancel, kept, trips, nil
}

// unreadableSplit is a door's rule for live legs whose split cannot be read
// (cancelLiveLegs). The doors differ on purpose, and each passes its own.
type unreadableSplit int

const (
	// unreadableCancelsNone: a chapter closes and the demand goes on (the
	// dissolve, which then holds the dig; the failure door; the chapter end).
	// The next event asks again.
	unreadableCancelsNone unreadableSplit = iota
	// unreadableCancelsAll: the job is ending (the parent's cascade, a clear's
	// end), and holding the cancel on a read would leave legs running under an
	// ended parent. A lifted leg among them is then a cancelled carrier, which
	// the cancel-return watch returns to a declared source.
	unreadableCancelsAll
)

// cancelLiveLegs is the cancel loop of the five doors that close a dig's
// chapter by cancelling its live legs: EndClear, the dissolve, the failure door,
// the parent's cascade and the chapter end. It splits live (splitLiftedLegs),
// applies the door's rule when the split cannot be read, says once per kept leg
// why it is kept, and cancels the rest with CancelOrder's station, reason and
// cause. finishCutCascade asks the splitter alone: it only probes.
//
// cancelled is every leg it asked CancelOrder to end (a refused transition is
// CancelOrder's to log); err is the unreadable split, after the rule has run.
// Statements: the splitter's.
func (d *Dispatcher) cancelLiveLegs(parentOrderID int64, live []*orders.Order, stationID, reason string,
	cause CancelCause, unreadable unreadableSplit) (cancelled, kept []*orders.Order, err error) {
	cancelled, kept, trips, err := d.splitLiftedLegs(live)
	if err != nil {
		cancelled, kept = nil, nil
		what := "cancelling no leg"
		if unreadable == unreadableCancelsAll {
			cancelled, what = live, "cancelling every live leg"
		}
		log.Printf("dispatch: compound %d: %v — %s (%s)", parentOrderID, err, what, reason)
	}
	for _, leg := range kept {
		log.Printf("dispatch: compound %d keeps leg %d — its bin is %s, so the leg finishes its trip (%s)",
			parentOrderID, leg.ID, trips[leg.ID], reason)
	}
	for _, leg := range cancelled {
		d.lifecycle.CancelOrder(leg, stationID, reason, cause)
	}
	return cancelled, kept, err
}

// dissolveCompound abandons a dig without terminating the demand behind it:
// a stale plan is neither finished nor failed. It adds no status (the legs
// carry reshuffleDissolveDetail) and does not transition the parent: it is
// reachable under the scanner's scanMu, and the cancels' events fire in line;
// the cancel handler hops and the terminal arm returns the parent
// (digWasDissolved). It releases the lane lock, since the re-plan refuses a
// locked lane whoever holds it, except a leg whose bin has left its pickup
// (splitLiftedLegs), which is kept with its lane until it lands. One dissolve
// is one decision: a per-parent try-guard makes a re-entered pass decide
// nothing. Blockers already moved stay where they landed.
// PIN: TestDissolve_ASecondPassDuringADissolveDecidesNothing
func (d *Dispatcher) dissolveCompound(parentOrderID int64, why string) error {
	if !d.beginDissolve(parentOrderID) {
		d.dbg("dispatch: dig %d is already being dissolved by another pass — not deciding it twice", parentOrderID)
		return nil
	}
	defer d.endDissolve(parentOrderID)

	heldLanes := d.digLanesHeld(parentOrderID)
	children, err := d.db.ListChildOrders(parentOrderID)
	if err != nil {
		// Without the child list nothing can be cancelled, so a dissolve cannot be
		// completed — and a HALF-dissolved compound is worse than a held one. Leave
		// it; the next redrive tries again.
		log.Printf("dispatch: dissolve compound %d: list children: %v (leaving the dig held)", parentOrderID, err)
		return err
	}
	parent, err := d.db.GetOrder(parentOrderID)
	if err != nil || parent == nil {
		log.Printf("dispatch: dissolve compound %d: load parent: %v (leaving the dig held)", parentOrderID, err)
		return err
	}

	// A dig being torn down is not one to re-plan: a parent that left
	// `reshuffling` (cancelled, failed) is ending, and the teardowns cancel
	// children first. A gate-staged parent never entered it and is dissolved: the
	// dissolve transitions no parent, and refusing would hold its chapter open.
	// PIN: TestStagedParent_DissolverNotRefused
	if parent.Status != StatusReshuffling && !IsGateStaged(parent) {
		d.dbg("dispatch: not dissolving compound %d — its parent is %s, so the dig is being torn down, "+
			"not re-planned", parentOrderID, parent.Status)
		return nil
	}

	// WHICH LEGS HAVE LIFTED THEIR BIN (splitLiftedLegs: carried or set down).
	// Unreadable is not "none", so the dig stays held and the next redrive asks
	// again, as it does when the child list cannot be read.
	var live []*orders.Order
	for _, child := range children {
		if !protocol.IsTerminal(child.Status) {
			live = append(live, child)
		}
	}
	// Uncoded on purpose: TermReshuffleError would bucket these rows as failed,
	// and the demand survives; changing that is its own decision. Same at every
	// teardown below.
	cancelled, kept, err := d.cancelLiveLegs(parentOrderID, live, parent.Requester(), reshuffleDissolveDetail,
		CancelCause{}, unreadableCancelsNone)
	if err != nil {
		return err
	}
	if len(cancelled) == 0 {
		d.dbg("dispatch: not dissolving compound %d — no leg is left to cancel (%d kept, their bins lifted), "+
			"so another pass already has", parentOrderID, len(kept))
		return nil
	}

	log.Printf("dispatch: DISSOLVED dig %d — %s. Its remaining legs are cancelled and it re-plans against "+
		"the lane as it now stands; the demand survives.", parentOrderID, why)

	// A KEPT LEG KEEPS THE LANE AND THE PARENT: a carrier's robot is still in
	// the lane, and a set-down leg's confirm is what closes the chapter. The
	// chapter-end arm releases the lane when the kept leg ends (see the header).
	if len(kept) > 0 {
		return nil
	}

	// Before the parent can re-plan, and unconditionally. A gate-staged parent
	// is not re-planning, so the one decider keeps its lane while it still owes
	// it something, as at the success fork in AdvanceCompoundOrder.
	if IsGateStaged(parent) && !protocol.IsTerminal(parent.Status) {
		for _, laneID := range heldLanes {
			d.maybeReleaseDigOnLastBlockerOut(laneID)
		}
		return nil
	}
	d.unlockLaneForCompound(parentOrderID, heldLanes)
	return nil
}

// HandleChildOrderComplete is called when a child order completes.
func (d *Dispatcher) HandleChildOrderComplete(childOrder *orders.Order) {
	if childOrder.ParentOrderID == nil {
		return
	}
	d.AdvanceCompoundOrder(*childOrder.ParentOrderID)
}

// HandleChildOrderFailure closes the chapter a failed leg belonged to: it
// cancels the remaining live children (lifecycle.CancelOrder) but a leg whose
// bin has left its pickup (splitLiftedLegs), and leaves a home clear's legs to
// clearLegFailed. It does not fail the parent: a dig failing is congestion,
// and AdvanceCompoundOrder's chapter-closed arm disposes of it, re-driven by
// the cancels, which carry reshuffleLegFailedDetail for that reason. It does
// not release the lane: a cancelled but still-moving leg may be inside.
// redrive reports that it cancelled nothing, so the caller (the engine's
// failure subscriber) re-drives the parent off this goroutine.
// PIN: TestGate1_AChapterWhoseLastLegFailedDoesNotHauntTheNextOne
func (d *Dispatcher) HandleChildOrderFailure(parentOrderID, childOrderID int64) (redrive bool) {
	log.Printf("dispatch: child order %d failed in compound %d — closing the chapter, the demand re-plans",
		childOrderID, parentOrderID)

	children, err := d.db.ListChildOrders(parentOrderID)
	if err != nil {
		log.Printf("dispatch: list children for failed compound %d: %v", parentOrderID, err)
		return false
	}

	parent, err := d.db.GetOrder(parentOrderID)
	if err != nil {
		log.Printf("dispatch: load parent for failed compound %d: %v", parentOrderID, err)
		return false
	}

	// A HOME CLEAR IS NOT A DIG: a lost empty's move is its re-run's, a lost
	// partial's move ends the job (clearLegFailed). The sibling cancel below
	// would take the partial's move down with a failed empty's move.
	if IsClearParent(parent) {
		d.clearLegFailed(parent, childOrderID)
		return false
	}

	// A sibling whose bin has left its pickup is not cancelled: carried, it sets
	// the bin down; set down, it confirms and re-drives the chapter. Unreadable
	// cancels nothing; the reconciliation sweep re-drives.
	// PIN: TestDeliveredLeg_FailureDoor
	var live []*orders.Order
	for _, child := range children {
		if child.ID != childOrderID && !protocol.IsTerminal(child.Status) {
			live = append(live, child)
		}
	}
	cancelled, _, err := d.cancelLiveLegs(parentOrderID, live, parent.Requester(), reshuffleLegFailedDetail,
		CancelCause{}, unreadableCancelsNone)
	if err != nil {
		return false
	}

	// Nothing left to cancel means nothing re-drives the compound, so the caller
	// does, off this goroutine, on the engine's tracked group.
	// PIN: TestEngineStop_WaitsForTheAdvanceAfterALastLegFails
	return len(cancelled) == 0
}

// CancelOrderWithCascade is the cancel door for an order cancelled on
// somebody's instruction: the Edge's (HandleOrderCancel) and the web UI's
// (engine.CancelOrder). In this order: snapshot the lanes while the parent
// holds them (TerminalizeOrder deletes its reservations, so a later snapshot
// is empty and wakes nobody); cancel the parent before the children (so a
// child's re-drive cannot dissolve the dig and race the parent to `failed`);
// cascade; then release the lanes from the snapshot. The error is the order's
// own cancel, not written (LifecycleService.CancelOrder).
// PIN: TestCancelOrder_CascadesAfterResume
func (d *Dispatcher) CancelOrderWithCascade(order *orders.Order, stationID, reason string, cause CancelCause) error {
	heldLanes := d.digLanesHeld(order.ID)
	err := d.lifecycle.CancelOrder(order, stationID, reason, cause)
	d.cancelCompoundChildren(order, stationID, reason, cause, heldLanes)
	return err
}

// cancelCompoundChildren cancels the non-terminal children of a compound whose
// parent has ended, with their fleet orders, keeping only a leg whose bin has
// left its pickup (splitLiftedLegs). heldLanes is the caller's snapshot, taken
// before the parent's cancel deleted its reservations. The cause is the
// parent's ("parent order cancelled: ...").
func (d *Dispatcher) cancelCompoundChildren(parent *orders.Order, stationID, reason string, cause CancelCause, heldLanes []int64) {
	children, err := d.db.ListChildOrders(parent.ID)
	if err != nil {
		log.Printf("dispatch: cancel compound children for order %d: %v", parent.ID, err)
		return
	}

	// A leg whose bin has left its pickup is not cancelled by the parent's cancel
	// either: carrying, it finishes its store; set down, it confirms. Unreadable
	// cancels every live leg, unlike the dissolve: a person asked for this cancel.
	var live []*orders.Order
	for _, child := range children {
		if !protocol.IsTerminal(child.Status) {
			live = append(live, child)
		}
	}
	// The unreadable split is logged by the loop, which then cancels every live leg.
	_, _, _ = d.cancelLiveLegs(parent.ID, live, stationID, fmt.Sprintf("parent order cancelled: %s", reason), cause,
		unreadableCancelsAll)

	d.unlockLaneForCompound(parent.ID, heldLanes)
}

// unlockLaneForCompound ends a compound's claim on each lane in held and
// re-evaluates each one it freed: a dig lock dropping is a lane-clearing event
// no bin or order event can produce, since those fire before this runs. The
// lanes are passed in because by now they can be gone (TerminalizeOrder
// deletes the reservations, TestMouth_TerminalizeOrderDeletesRow), and an
// empty read wakes nobody. held may be empty (a no-op). Safe here: the
// evaluator's mutex, the group's (laneGateSerializer), is not held on any path
// to it, and the pass is idempotent.
// PIN: TestCompound_UnlockReleasesEveryLaneItHeldAndWakesEachOne
// PIN: TestOwnDigClose_NoDoorHoldsTheGateLock (no chapter-close door holds it)
// PIN: TestCensus_TheLaneHasOneReleaser (who takes it)
func (d *Dispatcher) unlockLaneForCompound(parentOrderID int64, held []int64) {
	if d.laneLock == nil {
		return
	}
	// It releases per lane (Unlock: owner and lane scoped), the lanes in held:
	// held comes from LanesHeldByOwner, so it names every lane the parent held
	// when its teardown began.
	for _, laneID := range held {
		d.laneLock.Unlock(laneID, parentOrderID)
	}
	for _, laneID := range held {
		d.EvaluateLaneReleases(laneID)
		// The group, not just the lane: a dweller under dig-holds-parking names this
		// lane from another one, and its terminal event already fired with the lock
		// still held. Without this its wake is the floor.
		d.EvaluateDwellersSharingGroupWith(laneID)
	}
}

// digLanesHeld snapshots the lanes a compound parent holds, for the teardown that
// is about to release them. CALL IT BEFORE THE DISPOSITION — see
// unlockLaneForCompound for why reading it afterwards answers nothing.
func (d *Dispatcher) digLanesHeld(parentOrderID int64) []int64 {
	if d.laneLock == nil {
		return nil
	}
	return d.laneLock.LanesHeldBy(parentOrderID)
}

// chapterStoppedShort disposes of a dig chapter that did not get through --
// dissolved, or a leg failed or was cancelled. One arm for every way a chapter
// stops short, and every one of them is terminal for this compound, which is
// why the caller returns unconditionally after it.
//
// openChildren and allTerminal are passed rather than recomputed: the caller
// splits the generation exactly once and four readers share it, which is what
// stops a re-planned dig reading as a failed one.
func (d *Dispatcher) chapterStoppedShort(
	parentOrderID int64,
	parent *orders.Order,
	children, openChildren []*orders.Order,
	hasFailedOrCancelled, allTerminal bool,
	heldLanes []int64,
) {
	// A config fault still fails the demand: no re-plan invents a node. Read off
	// the chapter that closed, not the open set.
	// PIN: TestCompoundGenerations_ALaterMarkerHidesAConfigFailedLeg
	broken := configFailedLeg(closingChapter(children, openChildren))

	// Close the rest of the chapter: what reaches here is a leg cancelled without
	// the chapter-end marker, and this cancels its live siblings (a failed leg is
	// a chapter boundary and HandleChildOrderFailure's), but a leg whose bin has
	// left its pickup. The partner of a swap is not touched: only a terminal leg
	// unwinds its sibling.
	if parent != nil && hasFailedOrCancelled && broken == nil {
		log.Printf("dispatch: compound order %d lost a leg — closing the rest of the chapter; "+
			"the demand re-plans (gate 1: a dig failure is congestion)", parentOrderID)
		var live []*orders.Order
		for _, c := range openChildren {
			if !protocol.IsTerminal(c.Status) {
				live = append(live, c)
			}
		}
		// The unreadable split is logged by the loop, which then cancels no leg.
		_, _, _ = d.cancelLiveLegs(parentOrderID, live, parent.Requester(), reshuffleLegFailedDetail,
			CancelCause{}, unreadableCancelsNone)
	}

	// Wait for the legs still moving: a refused cancel can leave one executing,
	// and re-planning under it would re-plan a lane it is still changing. Nothing
	// is unlocked on this path.
	if !allTerminal {
		d.dbg("dispatch: compound %d has stopped short but still has a leg in flight — "+
			"waiting for it to land", parentOrderID)
		return
	}
	// THE CONFIG FAULT FAILS THE DEMAND HERE, BELOW THE WAIT: failing the
	// demand releases its lane, and a leg still carrying its bin is inside it
	// (TestCompound_UnknownNodeOnTheLastLeg_FailsTheOrderWithTheLegsSentence).
	if broken != nil {
		log.Printf("dispatch: compound order %d has a leg that cannot be built (%s) — failing "+
			"the demand; this is a person's to fix, not congestion", parentOrderID, broken.ErrorDetail)
		if parent != nil {
			if err := d.lifecycle.Fail(parent, parent.Requester(), "reshuffle_error", broken.ErrorDetail); err != nil {
				log.Printf("dispatch: fail compound order %d: %v", parentOrderID, err)
			}
		}
		d.unlockLaneForCompound(parentOrderID, heldLanes)
		return
	}
	// Sealedness is not consulted: a dissolved dig has no more legs coming. A
	// dissolve of an open compound should also seal it, once compounds open.
	if parent != nil {
		// THE WORDS COME FROM HOW THE CHAPTER ENDED, not from which arm
		// reached this line. Under gate 1 a failed leg lands here too, and
		// telling a demand its "plan went stale" when a robot broke down
		// would put the wrong sentence in front of the operator reading the
		// board. One path, one disposition, two vocabularies.
		demandDetail := reshuffleDissolveDetail
		if chapterEndedInFailure(children) {
			demandDetail = legFailedDemandDetail(children)
		}
		// A gate-staged parent takes no transition (staged to pending or queued is
		// illegal, and cancelling would kill a demand whose own work is intact): it
		// parks with a cause and waits for the lane's re-ask (the evaluator, the 60s
		// lane floor, the chapter watchdog). A terminal one is excluded and falls
		// through to the arms the state machine refuses harmlessly.
		if IsGateStaged(parent) && !protocol.IsTerminal(parent.Status) {
			// Lane only, deliberately: the sentence's dig clause reads
			// "dig N is WORKING this lane", which is what this cause
			// exists to say is no longer true. The cause column carries
			// the exact fact; the sentence stays at the lane.
			d.setQueueReason(parent, protocol.QueueStorageRearranging, CauseStagedDigFailed,
				QueueParams{Lane: d.firstLaneName(heldLanes)})
			log.Printf("dispatch: compound %d lost a dig leg while staged at its mark — "+
				"no transition (staged has no path to queued; the demand is not what failed, "+
				"§R.91); the lane is re-asked on the next pass and the resume stays the "+
				"splice-append", parentOrderID)
		} else if err := d.lifecycle.Restart(parent, demandDetail); err != nil {
			log.Printf("dispatch: dissolved compound %d could not return its parent to "+
				"pending: %v (the demand is stranded in reshuffling; the reconciliation "+
				"sweep is the backstop)", parentOrderID, err)
		}
	}
	// Idempotent: the dissolve released it already. A gate-staged parent keeps
	// its lane while it still owes it (holderStillOwesTheLane,
	// legStillNeedsLane); the order-wide release is the re-plan path's.
	if IsGateStaged(parent) && !protocol.IsTerminal(parent.Status) {
		for _, laneID := range heldLanes {
			d.maybeReleaseDigOnLastBlockerOut(laneID)
		}
		return
	}
	d.unlockLaneForCompound(parentOrderID, heldLanes)
}
