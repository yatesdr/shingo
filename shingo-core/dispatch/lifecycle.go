// lifecycle.go is the order state machine driver. LifecycleService's typed
// methods (CancelOrder, ConfirmReceipt, Release, MarkInTransit, MarkStaged,
// MarkDelivered, Park, Dispatch, Fail, BeginReshuffle) take the caller's loaded
// *orders.Order, validate the transition against the transition table, persist
// atomically, then fire actions from actionMap. Side effects that need the
// engine go out as events through the Emitter, which engine wiring subscribes
// to, so the package stays self-contained.

package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/store"
	"shingocore/store/orders"
)

// IllegalTransition is returned when a (from, to) pair is not in
// protocol.validTransitions. errors.As-friendly.
type IllegalTransition struct {
	From protocol.Status
	To   protocol.Status
}

func (e IllegalTransition) Error() string {
	return fmt.Sprintf("illegal transition: %s → %s", e.From, e.To)
}

// WaitWithoutCause is returned when a write would move an order to `queued`
// with no code on its row. `queued` is the one place an order rests short of
// the fleet, and the row says why: the caller writes the cause first
// (WriteQueueDetail), then parks.
type WaitWithoutCause struct {
	OrderID int64
	From    protocol.Status
}

func (e WaitWithoutCause) Error() string {
	return fmt.Sprintf("order %d: %s → queued refused: no cause on the row", e.OrderID, e.From)
}

// IsIllegalTransition is a convenience for callers that want to branch on
// the error class without an explicit errors.As call.
func IsIllegalTransition(err error) bool {
	var it IllegalTransition
	return errors.As(err, &it)
}

// ConcurrentTransition is returned when the order's status changed in the DB
// between the caller loading it and this transition persisting. The write is
// refused rather than applied on top of whatever landed first.
//
// The transition guard below validates against the caller's own snapshot
// (ord.Status), so it cannot see a status written by another goroutine since
// the load. The compare-and-swap in the store is what catches that, and this
// is how it surfaces. Callers that hold an order across a blocking step (the
// fulfillment scanner, notably) should treat it as "someone else owns this
// order now" and stop, not retry.
type ConcurrentTransition struct {
	OrderID  int64
	Expected protocol.Status
	To       protocol.Status
}

func (e ConcurrentTransition) Error() string {
	return fmt.Sprintf("order %d moved concurrently: expected %s, refusing write to %s",
		e.OrderID, e.Expected, e.To)
}

// IsConcurrentTransition reports whether err is a refused concurrent write.
func IsConcurrentTransition(err error) bool {
	var ct ConcurrentTransition
	return errors.As(err, &ct)
}

// MovedUnderThePass reports a dispatch refused because the order moved since
// the pass read it: another caller won its ask (ConcurrentTransition), or its
// create's plan write was refused (orders.ErrPlanChangeRefused: cancelled or
// re-planned). Nothing was held and nothing was sent, so the caller yields and
// the next pass reads the order again; it is not the fleet refusing.
// PIN: TestMovedUnderThePass, TestScanner_APlanChangedUnderTheCreateYields
func MovedUnderThePass(err error) bool {
	return IsConcurrentTransition(err) || errors.Is(err, orders.ErrPlanChangeRefused)
}

// Event is the audit/context payload for a transition. Not a routing
// key — the (from, to) pair routes; this carries data actions and audit
// need. PreviousStatus is set by transition() before firing actions.
type Event struct {
	Actor          string
	Reason         string
	PreviousStatus protocol.Status // populated by transition() before action dispatch
	StationID      string          // for emitter calls that need station context
	RobotID        string
	ErrorCode      string
	ErrorDetail    string
	// Ref is what the reason CONCERNS — node / payload / peer. Persisted to
	// order_history.ref as JSONB (migration 55). The live terminal-code
	// distribution is two values, so the code alone answers nothing and the
	// reference is what makes a reason actionable.
	Ref protocol.TermRef
	// Tell is what the order's station is told beside the status, for the
	// facts the row does not hold: the sentence (Detail; the write's own
	// history detail when empty), the ETA, the fault clock, a failure's code
	// (FailWithRef). A RobotID named here (or on RobotID above) is written with
	// the status. The status, robot, wait and version the station is sent are
	// the row's after the write.
	Tell protocol.OrderUpdate
}

// tellOf is the event's tell, naming the event's robot when the tell does not.
func (s *LifecycleService) tellOf(ev Event) protocol.OrderUpdate {
	t := ev.Tell
	if t.RobotID == "" {
		t.RobotID = ev.RobotID
	}
	return t
}

// Action runs after the status update is persisted. Actions may write to
// the store, emit events, etc. Actions returning an error are LOGGED but
// do not roll back the transition.
//
// Actions are kept dispatch-internal — they may use s.db, s.backend,
// s.emitter, but not engine-level callbacks. Engine-side side effects
// (sendToEdge, swap-peer unwind) react to emitted events via the
// EventBus subscription pattern.
type Action func(s *LifecycleService, ord *orders.Order, ev Event) error

// transitionKey is (from, to) — the action map key.
type transitionKey struct {
	from protocol.Status
	to   protocol.Status
}

// actionMap registers actions per (from, to) transition. Pure transitions
// (status update + audit only, no other side effects) do not need entries.
//
// Engine-side reactions live in the EventBus subscriptions in
// engine/wiring.go and engine/wiring_*.go. Actions here emit the events
// those subscriptions consume.
var actionMap = map[transitionKey][]Action{
	// Delivery: fleet-reported. Fires the order-completed event so engine
	// wiring can apply bin arrival, send the edge update, and run
	// completion logic in handleOrderCompleted.
	{from: StatusInTransit, to: StatusDelivered}:  {fireCompleted},
	{from: StatusStaged, to: StatusDelivered}:     {fireCompleted},
	{from: StatusDispatched, to: StatusDelivered}: {fireCompleted},

	// Confirm: edge confirmed receipt. Fires the order-completed event
	// (same reaction — the completion handler is idempotent).
	{from: StatusDelivered, to: StatusConfirmed}: {fireCompleted},

	// Compound parent reaching terminal: emit completed so wiring can
	// unlock the lane and clean up.
	{from: StatusReshuffling, to: StatusConfirmed}: {fireCompleted},

	// A parent back at the ladder's start: a complex parent whose dig
	// finished (ResumeCompound) or was dissolved (Restart). Not waiting, so not
	// `queued`; fireResumed hands it to the engine's acquire, and the station
	// hears each step from its write.
	{from: StatusReshuffling, to: StatusPending}: {fireResumed},

	// Cancel paths from any non-terminal status notify engine wiring
	// via the EventBus cancellation event.
	{from: StatusPending, to: StatusCancelled}:      {fireCancelled},
	{from: StatusSourcing, to: StatusCancelled}:     {fireCancelled},
	{from: StatusQueued, to: StatusCancelled}:       {fireCancelled},
	{from: StatusAcknowledged, to: StatusCancelled}: {fireCancelled},
	{from: StatusDispatched, to: StatusCancelled}:   {fireCancelled},
	{from: StatusInTransit, to: StatusCancelled}:    {fireCancelled},
	{from: StatusStaged, to: StatusCancelled}:       {fireCancelled},
	{from: StatusDelivered, to: StatusCancelled}:    {fireCancelled},
	{from: StatusReshuffling, to: StatusCancelled}:  {fireCancelled},

	// Faulted: entered when fleet reports transient failure. Fires the
	// faulted event so engine wiring can start the grace timer.
	{from: StatusDispatched, to: StatusFaulted}:   {fireFaulted},
	{from: StatusAcknowledged, to: StatusFaulted}: {fireFaulted},
	{from: StatusInTransit, to: StatusFaulted}:    {fireFaulted},
	{from: StatusStaged, to: StatusFaulted}:       {fireFaulted},

	// Faulted outgoing: reuse existing events.
	{from: StatusFaulted, to: StatusInTransit}: {fireFaultedRecovered},
	{from: StatusFaulted, to: StatusDelivered}: {fireCompleted},
	{from: StatusFaulted, to: StatusFailed}:    {fireFailed},
	{from: StatusFaulted, to: StatusCancelled}: {fireCancelled},

	// Failure paths notify engine wiring via the EventBus failure event, which
	// sends home a bin the failed order had set down short of its last drop
	// (engine returnSetDownBins). Delivered → Failed covers the rare
	// post-delivery failure (crash recovery, late detection of bad delivery).
	{from: StatusPending, to: StatusFailed}:      {fireFailed},
	{from: StatusSourcing, to: StatusFailed}:     {fireFailed},
	{from: StatusQueued, to: StatusFailed}:       {fireFailed},
	{from: StatusAcknowledged, to: StatusFailed}: {fireFailed},
	{from: StatusDispatched, to: StatusFailed}:   {fireFailed},
	{from: StatusInTransit, to: StatusFailed}:    {fireFailed},
	{from: StatusStaged, to: StatusFailed}:       {fireFailed},
	{from: StatusDelivered, to: StatusFailed}:    {fireFailed},
	{from: StatusReshuffling, to: StatusFailed}:  {fireFailed},

	// Skipped: dispatcher-side terminal for "the work was never needed".
	// Only the pre-fleet statuses can reach this — once the fleet owns the
	// order (Acknowledged onward) the resolution is fail or cancel.
	{from: StatusPending, to: StatusSkipped}:  {fireSkipped},
	{from: StatusSourcing, to: StatusSkipped}: {fireSkipped},
	{from: StatusQueued, to: StatusSkipped}:   {fireSkipped},
}

// transition is the shared driver. Validates (from, to) against
// protocol.validTransitions, persists the new status (a terminal one through
// TerminalizeOrderWithReason, a compare-and-swap on "still live" that also
// releases the order's holds; any other through UpdateOrderStatusFromWithReason,
// a compare-and-swap on the status this caller loaded), then fires actionMap
// actions.
//
// Returns IllegalTransition if the transition is not allowed.
// Returns the store error if persistence fails (status unchanged).
// Action errors are logged but not returned — the transition has happened.
func (s *LifecycleService) transition(ord *orders.Order, to protocol.Status, ev Event) error {
	from := ord.Status
	if !protocol.IsValidTransition(from, to) {
		return IllegalTransition{From: from, To: to}
	}
	if to == StatusDispatched {
		// `dispatched` names the fleet's job (orders_dispatched_names_its_job), and
		// only the fleet's yes knows it: Dispatch writes both in one statement.
		return fmt.Errorf("transition: %s→%s is the fleet's yes; LifecycleService.Dispatch writes it with the vendor id",
			from, to)
	}
	if to == StatusQueued && ord.QueueCode == "" {
		return WaitWithoutCause{OrderID: ord.ID, From: from}
	}
	ev.PreviousStatus = from

	// One chokepoint: every terminal target releases claims and reservations
	// atomically via TerminalizeOrder (keyed on IsTerminal, so a new terminal
	// cannot skip release); a non-terminal target CASes on `from`. Each write
	// tells the order's station in its own transaction (queueTellTx).
	tell := s.tellOf(ev)
	var err error
	var told orders.Told
	var ended store.Ended
	if protocol.IsTerminal(to) {
		detail := ev.ErrorDetail
		if detail == "" {
			detail = ev.Reason
		}
		// Terminal writes CAS on "still live" (see store.TerminalizeOrder). A
		// loser still releases this order's claims + reservations — only the
		// status write and the history row belong to the winner — so a refusal
		// here never strands a hold.
		var won bool
		told, ended, won, err = s.db.TerminalizeOrderWithReason(ord.ID, to, detail, s.historyReason(ord, to, ev), tell)
		if err == nil && !won {
			return ConcurrentTransition{OrderID: ord.ID, Expected: from, To: to}
		}
		// A won cancel stops the job its ending finds on the row (a handover's
		// yes that landed after the caller read the order names a job only this
		// write sees), else the caller's copy's, before the cancelled event
		// fires. A refused stop is left to the terminate chase.
		// PIN: TestHandover_ACancelQueuedBehindTheYesStopsTheFleetJob
		// PIN: TestCancelOrder_ACancelReadBeforeTheYesStopsTheFleetJob
		if err == nil && to == StatusCancelled {
			job := ended.Job
			if job == "" {
				job = ord.VendorOrderID
			}
			if job != "" {
				s.stopFleetJob(job)
			}
		}
	} else {
		detail := ev.Reason
		if detail == "" {
			detail = fmt.Sprintf("%s → %s by %s", from, to, ev.Actor)
		}
		// Compare-and-swap on `from`: the guard above proves the transition
		// legal only from the status this caller loaded, and another goroutine
		// may have moved or terminalized the order since.
		var moved bool
		told, moved, err = s.db.UpdateOrderStatusFromWithReason(ord.ID, string(from), string(to), detail, s.historyReason(ord, to, ev), tell)
		if err == nil && !moved {
			return ConcurrentTransition{OrderID: ord.ID, Expected: from, To: to}
		}
	}
	if err != nil {
		return fmt.Errorf("persist %s→%s: %w", from, to, err)
	}
	s.afterTransition(ord, from, to, told, ended, ev)
	return nil
}

// transitionTx is transition's write on the caller's transaction, for a caller
// that commits the status with other work: acquireHand's slot, bins and lanes,
// a tap that ends the trip its cart no longer owes (skipTx), or a receipt
// (confirmTx). Of the terminals it writes `skipped` and `confirmed`: the others
// stop a fleet job, which is transition's to do.
//
// It does NOT touch ord or run the transition's actions: it returns the
// function that does both, which the caller runs once its commit succeeds. A
// 0-row CAS is a ConcurrentTransition, as in transition.
func (s *LifecycleService) transitionTx(tx *sql.Tx, ord *orders.Order, to protocol.Status, ev Event) (func(), error) {
	from := ord.Status
	if !protocol.IsValidTransition(from, to) {
		return nil, IllegalTransition{From: from, To: to}
	}
	if protocol.IsTerminal(to) && to != StatusSkipped && to != StatusConfirmed {
		return nil, fmt.Errorf("transitionTx: %s→%s is terminal; terminal writes go through transition", from, to)
	}
	if to == StatusQueued && ord.QueueCode == "" {
		return nil, WaitWithoutCause{OrderID: ord.ID, From: from}
	}
	ev.PreviousStatus = from
	detail := ev.Reason
	if detail == "" {
		detail = fmt.Sprintf("%s → %s by %s", from, to, ev.Actor)
	}
	// The station's tell rides tx with the status: it is sent if and only if
	// the caller commits.
	var told orders.Told
	var ended store.Ended
	var moved bool
	var err error
	if protocol.IsTerminal(to) {
		told, ended, moved, err = s.db.TerminalizeOrderTx(tx, ord.ID, to, detail, s.historyReason(ord, to, ev), s.tellOf(ev))
	} else {
		told, moved, err = s.db.UpdateOrderStatusFromWithReasonTx(tx, ord.ID, string(from), string(to), detail, s.historyReason(ord, to, ev), s.tellOf(ev))
	}
	if err != nil {
		return nil, fmt.Errorf("persist %s→%s: %w", from, to, err)
	}
	if !moved {
		return nil, ConcurrentTransition{OrderID: ord.ID, Expected: from, To: to}
	}
	return func() { s.afterTransition(ord, from, to, told, ended, ev) }, nil
}

// afterTransition is what a transition does once its write has committed: the
// in-memory order catches up with the row the write read back (its status, its
// robot, the version its station was told), a quality hold the end put back is
// pushed to the stations, the futility detector sees the step, and the
// transition's actions run.
func (s *LifecycleService) afterTransition(ord *orders.Order, from, to protocol.Status, told orders.Told, ended store.Ended, ev Event) {
	ord.Status = to
	ord.Version = told.Version
	if told.RobotID != "" {
		ord.RobotID = told.RobotID
	}
	// The store cleared the wait in the same write (waitEndsSQL; terminalize
	// always). Mirror it, or the copy in hand still holds the old sentence and
	// setQueueReason's unchanged-cause short-circuit would refuse to re-write it
	// when the order parks again under the same cause — a fleet refusal demoting
	// dispatched→queued is exactly that — leaving a waiting order blank.
	if !protocol.CanHoldWait(protocol.Status(to)) {
		ord.QueueReason, ord.QueueCode, ord.QueueCause = "", "", ""
	}
	if ended.HeldAgain != 0 {
		s.emitter.EmitBinHeld(ended.HeldAgain)
	}

	// Futility accounting, for every write through transition(). Not every
	// status write goes through it (FailAtomic, the orders.Create INSERT, the
	// .golangci.yml carve-outs: transitions.md, "What bypasses transition()").
	s.noteFutility(ord, from, to, ev)

	for _, action := range actionMap[transitionKey{from, to}] {
		if err := action(s, ord, ev); err != nil {
			log.Printf("dispatch: action failed on %s→%s for order %d: %v", from, to, ord.ID, err)
		}
	}
}

// historyReason assembles the typed reason for the order_history row: the
// event's ErrorCode and Actor, and on a row into `queued` the queue code (the
// history row is that reason's only time series, since orders.queue_code is
// overwritten in place). A door writes the reason while the order is still
// `pending` and this carries it onto the park's row. The reference defaults to
// the order's own node and payload when the call site set none: what the order
// is for.
func (s *LifecycleService) historyReason(ord *orders.Order, to protocol.Status, ev Event) store.HistoryReason {
	r := store.HistoryReason{Code: ev.ErrorCode, Actor: ev.Actor, Ref: ev.Ref}

	if protocol.IsWaiting(to) {
		// A terminal code on a waiting row would be a category error.
		r.Code = ord.QueueCode
	}

	if r.Ref.Empty() {
		r.Ref = protocol.TermRef{Node: ord.ProcessNode, Payload: ord.PayloadCode}
		if r.Ref.Node == "" {
			r.Ref.Node = ord.DeliveryNode
		}
	}
	return r
}

// noteFutility feeds the rate-per-tuple detector: in_transit resets the
// tuple, and a terminal that never reached in_transit increments it.
//
// No-op when the detector is disabled (nil), which is also the whole cost on
// a plant that has not turned it on.
func (s *LifecycleService) noteFutility(ord *orders.Order, from, to protocol.Status, ev Event) {
	if s.futility == nil {
		return
	}
	key := FutilityKey{
		StationID:   ord.Requester(),
		ProcessNode: ord.ProcessNode,
		PayloadCode: ord.PayloadCode,
	}

	if to == StatusInTransit {
		s.futility.NoteInTransit(key)
		return
	}
	if !protocol.IsTerminal(to) {
		return
	}

	// Did this order ever get a robot moving? `from` cannot say (an order
	// reaches a terminal from many states); the history can. One indexed
	// EXISTS per terminal.
	reached, err := s.db.OrderEverReachedStatus(ord.ID, string(StatusInTransit))
	if err != nil {
		// Fail closed: do not count an order we could not classify. An
		// over-count here would put a false FUTILITY line in the journal,
		// which is worse than a missed one on an observe-only detector.
		s.dbg("futility: classify order %d: %v", ord.ID, err)
		return
	}
	if reached {
		return
	}

	reason := ev.Reason
	if reason == "" {
		reason = ev.ErrorDetail
	}
	s.futility.NoteFutileTerminal(key, ord.ID, string(to), reason)
}

// ── Public typed methods ────────────────────────────────────────────────

// CancelCause is the machine-readable half of a cancel: who ended the order and
// why, in order_history's actor and code columns. A parameter, because only the
// call site knows a person's Terminate from a machine's partner unwind. Code is
// optional: ClassifyTermCode reads the prose only when the code is empty, so a
// code changes a cancel's bucket; the machine teardowns whose honest code would
// move them to failed are left uncoded, noted at each.
type CancelCause struct {
	// Code lands in order_history.code. Empty means "no better than the prose",
	// which is where every cancel was before this existed.
	Code protocol.TermCode
	// Actor is the PERSON, when a person did it. Empty means the station itself
	// did it and lands as "system:"+stationID, which is what every cancel used
	// to say whether or not it was true.
	Actor string
}

// CancelOrder transitions any non-terminal status to Cancelled: it writes the
// status atomically (with bin claim release), then the ending stops the fleet
// job (transition). Written first, so the fleet's stop echo finds the order
// cancelled with its who and why and does not end it again as a fleet stop.
// Caller supplies the loaded order, the station ID for the emitter, a reason,
// and who and why (CancelCause). A cancel that was not written is logged here and
// is the error, for a caller that answers somebody.
// PIN: TestCancelOrder_TheFleetsStopEchoKeepsWhoCancelled
func (s *LifecycleService) CancelOrder(ord *orders.Order, stationID, reason string, cause CancelCause) error {
	if protocol.IsTerminal(ord.Status) {
		// Idempotent: already terminal, nothing to do. Mirrors the
		// behaviour of the previous implementation (which silently
		// no-op'd via the inline terminal check).
		return nil
	}

	actor := cause.Actor
	if actor == "" {
		actor = "system:" + stationID
	}
	err := s.transition(ord, StatusCancelled, Event{
		Actor:     actor,
		Reason:    reason,
		ErrorCode: string(cause.Code),
		StationID: stationID,
	})
	if err != nil {
		log.Printf("dispatch: cancel order %d: %v", ord.ID, err)
	}
	return err
}

// stopFleetJob asks the fleet to stop a job of an order Core is cancelling: the
// one its caller's copy names (CancelOrder), or the one its ending found on the
// row (transition). A refusal is logged and does not hold the cancel.
func (s *LifecycleService) stopFleetJob(vendorOrderID string) {
	if err := s.backend.CancelOrder(vendorOrderID); err != nil {
		log.Printf("dispatch: cancel vendor order %s: %v", vendorOrderID, err)
		s.dbg("cancel fleet error: vendor_id=%s: %v", vendorOrderID, err)
		return
	}
	s.dbg("cancel fleet ok: vendor_id=%s", vendorOrderID)
}

// ConfirmReceipt transitions Delivered → Confirmed with a receipt (confirmTx).
// Idempotent: returns (false, nil) if the order is already completed.
//
// Signature preserved from Derek's original.
func (s *LifecycleService) ConfirmReceipt(ord *orders.Order, stationID, receiptType string, finalCount int64) (bool, error) {
	if ord.CompletedAt != nil {
		s.dbg("delivery receipt: uuid=%s already completed", ord.EdgeUUID)
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	after, err := s.confirmTx(tx, ord, stationID, receiptType, finalCount)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("confirm order %d: %w", ord.ID, err)
	}
	after()
	return true, nil
}

// confirmTx is a receipt's writes on the caller's transaction, the status and
// completed_at: the caller runs the function it returns once its commit has
// succeeded.
func (s *LifecycleService) confirmTx(tx *sql.Tx, ord *orders.Order, stationID, receiptType string, finalCount int64) (func(), error) {
	after, err := s.transitionTx(tx, ord, StatusConfirmed, Event{
		Actor:     "edge:" + stationID,
		Reason:    fmt.Sprintf("receipt: %s, count: %d", receiptType, finalCount),
		StationID: stationID,
	})
	if err != nil {
		return nil, err
	}
	if err := orders.Complete(tx, ord.ID); err != nil {
		return nil, fmt.Errorf("complete order %d: %w", ord.ID, err)
	}
	return after, nil
}

// Release transitions Staged → InTransit. Used by the complex order
// release-from-staging path. The wait-index increment and fleet release
// happen in the caller (complex.go); this just validates and persists
// the status change.
func (s *LifecycleService) Release(ord *orders.Order, actor string) error {
	return s.transition(ord, StatusInTransit, Event{
		Actor:  actor,
		Reason: fmt.Sprintf("released from staging (wait %d)", ord.WaitIndex),
	})
}

// MarkInTransit transitions to InTransit. Called by the wiring layer
// after fleet.MapState identifies the vendor state as in-transit.
// tell is what the station hears beside it (the fleet's state, the ETA).
func (s *LifecycleService) MarkInTransit(ord *orders.Order, robotID, actor string, tell protocol.OrderUpdate) error {
	return s.transition(ord, StatusInTransit, Event{
		Actor:   actor,
		Reason:  "fleet reported in transit",
		RobotID: robotID,
		Tell:    tell,
	})
}

// Acknowledge transitions Submitted|Queued → Acknowledged. Called by
// the wiring layer when the fleet ACKs a previously-submitted order.
// Pure transition — no side effects fire (the actionMap has no entry
// for any (*, Acknowledged) pair).
func (s *LifecycleService) Acknowledge(ord *orders.Order, actor string) error {
	return s.transition(ord, StatusAcknowledged, Event{
		Actor:  actor,
		Reason: "fleet acknowledged order",
	})
}

// MarkStaged transitions InTransit → Staged. Called when the fleet
// reports the robot is dwelling at a staging node.
// tell is what the station hears beside it (the fleet's state and robot).
func (s *LifecycleService) MarkStaged(ord *orders.Order, actor string, tell protocol.OrderUpdate) error {
	return s.transition(ord, StatusStaged, Event{
		Actor:  actor,
		Reason: "fleet reported dwelling at staging node",
		Tell:   tell,
	})
}

// MarkDelivered transitions {InTransit, Staged, Dispatched} → Delivered.
// Called when the fleet reports the order has been delivered.
// tell is what the station hears beside it (the fleet's state and robot).
func (s *LifecycleService) MarkDelivered(ord *orders.Order, actor string, tell protocol.OrderUpdate) error {
	return s.transition(ord, StatusDelivered, Event{
		Actor:  actor,
		Reason: "fleet reported delivered",
		Tell:   tell,
	})
}

// Park moves an order its hand could not take into `queued`, the one place an
// order rests short of the fleet. The cause goes on the row first
// (WriteQueueDetail); Park refuses a row with none (WaitWithoutCause). An order
// already `queued` is left where it is. No action fires on pending → queued:
// the park's own write tells the station, in its transaction (queueTellTx).
func (s *LifecycleService) Park(ord *orders.Order, actor string) error {
	if ord.Status == StatusQueued {
		return nil
	}
	return s.transition(ord, StatusQueued, Event{
		Actor:  actor,
		Reason: ord.QueueReason,
	})
}

// Dispatch is the fleet's yes: the one write of `dispatched`, made when the
// fleet has created the job Core asked it for (vendorOrderID, the order's ask).
// One statement guarded on the status the order rests in and on that ask moves
// it to `dispatched` naming the job, with robotID (the robot the create
// assigned, or none: one from an earlier attempt is not this job's) and the node
// a plain order's robot lifts at, and clears the ask and the wait; its history
// row and the station's tell commit with it (store.DB.FleetYes).
// ConcurrentTransition means the row no longer holds the ask: only an ending moves
// a row with an ask open, so the order ended during the create, and the caller
// cancels its job.
func (s *LifecycleService) Dispatch(ord *orders.Order, vendorOrderID, robotID, actor string, actions map[string]string) error {
	from := ord.Status
	if !protocol.IsValidTransition(from, StatusDispatched) {
		return IllegalTransition{From: from, To: StatusDispatched}
	}
	ev := Event{Actor: actor, Reason: fmt.Sprintf("vendor order %s created", vendorOrderID),
		RobotID: robotID, PreviousStatus: from}
	source := ord.SourceNode
	if ord.Coordinated {
		source = "" // its row follows its plan (storePlan)
	}
	told, moved, err := s.db.FleetYes(ord.ID, from, vendorOrderID, robotID, source, actions, ev.Reason,
		s.historyReason(ord, StatusDispatched, ev), s.tellOf(ev))
	if err != nil {
		return fmt.Errorf("persist %s→%s: %w", from, StatusDispatched, err)
	}
	if !moved {
		return ConcurrentTransition{OrderID: ord.ID, Expected: from, To: StatusDispatched}
	}
	ord.VendorOrderID, ord.VendorState, ord.AskedVendorOrderID = vendorOrderID, "CREATED", ""
	ord.RobotID = told.RobotID
	ord.BlockActions = actions
	s.afterTransition(ord, from, StatusDispatched, told, store.Ended{}, ev)
	return nil
}

// Fail transitions any non-terminal status to Failed through transition's
// terminal write (store.TerminalizeOrderWithReason), which also releases the
// order's claims and reservations.
func (s *LifecycleService) Fail(ord *orders.Order, stationID, errorCode, detail string) error {
	return s.FailWithRef(ord, stationID, errorCode, detail, protocol.TermRef{})
}

// FailWithRef is Fail with an explicit reference on the terminal row, for grace
// expiry: the fleet's reason from the start of the fault window is gone from
// the poller's memory by the deadline (rds/poller.go), and the terminal row is
// the last place to keep it. An empty ref behaves as Fail. The station's tell
// carries errorCode (protocol.OrderUpdate.ErrorCode), on which the Edge clears
// a changeover drop (engine.handleNodeOrderFailed).
func (s *LifecycleService) FailWithRef(ord *orders.Order, stationID, errorCode, detail string, ref protocol.TermRef) error {
	if protocol.IsTerminal(ord.Status) {
		return IllegalTransition{From: ord.Status, To: StatusFailed}
	}
	return s.transition(ord, StatusFailed, Event{
		Actor:       "system:" + stationID,
		Reason:      detail,
		ErrorCode:   errorCode,
		ErrorDetail: detail,
		StationID:   stationID,
		Ref:         ref,
		Tell:        protocol.OrderUpdate{ErrorCode: errorCode},
	})
}

// Skip transitions a dispatcher-side status (Pending|Sourcing|Submitted|Queued)
// to Skipped — the "the work was never needed" terminal. Distinct from Fail
// because skipped orders are not alarms: the world already advanced past
// the order's purpose (e.g. complex evac with no bin at any pickup node).
// The same terminal write and claim release as Fail
// (store.TerminalizeOrderWithReason).
func (s *LifecycleService) Skip(ord *orders.Order, stationID, errorCode, detail string) error {
	if protocol.IsTerminal(ord.Status) {
		return IllegalTransition{From: ord.Status, To: StatusSkipped}
	}
	return s.transition(ord, StatusSkipped, skipEvent(stationID, errorCode, detail))
}

// skipTx is Skip on the caller's transaction (transitionTx): the caller runs
// the function it returns once its commit has succeeded.
func (s *LifecycleService) skipTx(tx *sql.Tx, ord *orders.Order, stationID, errorCode, detail string) (func(), error) {
	return s.transitionTx(tx, ord, StatusSkipped, skipEvent(stationID, errorCode, detail))
}

func skipEvent(stationID, errorCode, detail string) Event {
	return Event{
		Actor:       "system:" + stationID,
		Reason:      detail,
		ErrorCode:   errorCode,
		ErrorDetail: detail,
		StationID:   stationID,
	}
}

// BeginReshuffle transitions {Pending, Queued} → Reshuffling for a compound
// parent order: the order whose source is buried becomes its dig's parent, in
// the acquire that found the burial (at birth, or on a later pass).
func (s *LifecycleService) BeginReshuffle(ord *orders.Order, reason string) error {
	return s.transition(ord, StatusReshuffling, Event{
		Actor:  "system",
		Reason: reason,
	})
}

// CompleteCompound transitions Reshuffling → Confirmed for a compound
// parent order whose children all completed successfully. Wraps the
// internal transition() driver with the canonical Reshuffling-complete
// event payload so the (Reshuffling, Confirmed) actionMap entry fires
// fireCompleted.
func (s *LifecycleService) CompleteCompound(ord *orders.Order) error {
	return s.transition(ord, StatusConfirmed, Event{
		Actor:     "system",
		Reason:    "reshuffle complete",
		StationID: ord.Requester(),
	})
}

// ResumeCompound transitions Reshuffling → Pending for a complex parent whose
// buried-bin reshuffle finished: its one acquire runs at once (fireResumed)
// against the now-reachable source. A separate method from CompleteCompound,
// which terminates the parent; AdvanceCompoundOrder's chapter end picks between
// them on IsCoordinated.
func (s *LifecycleService) ResumeCompound(ord *orders.Order) error {
	return s.Restart(ord, "reshuffle complete; parent back to pending for its acquire")
}

// Restart moves a compound parent from `reshuffling` back to `pending`: its dig
// finished or was dissolved, and the transition's action runs its one acquire.
// It clears the cause first: every cause that parked the parent before the dig
// describes a wait that has ended, and the acquire writes the real one if it
// parks again; cleared after the transition, the clear could land on top of it.
func (s *LifecycleService) Restart(ord *orders.Order, reason string) error {
	if err := s.db.SetOrderQueueDetail(ord.ID, "", "", ""); err != nil {
		// Best-effort, like every other queue-detail write: a stale sentence is
		// worth a log line, never worth failing the restart.
		log.Printf("dispatch: clear queue_reason on restart for order %d: %v", ord.ID, err)
	} else {
		ord.QueueReason, ord.QueueCode, ord.QueueCause = "", "", ""
	}
	return s.transition(ord, StatusPending, Event{
		Actor:     "system",
		Reason:    reason,
		StationID: ord.Requester(),
	})
}

// MarkPending and MarkReshuffling are deleted: a status written as an initial
// value skips transition() and its check.

// ── Action implementations ──────────────────────────────────────────────

func fireCompleted(s *LifecycleService, ord *orders.Order, ev Event) error {
	s.emitter.EmitOrderCompleted(ord.ID, ord.EdgeUUID, ev.StationID, ord.RecoversOrderID)
	return nil
}

func fireCancelled(s *LifecycleService, ord *orders.Order, ev Event) error {
	code := protocol.TermCode(ev.ErrorCode)
	s.emitter.EmitOrderCancelled(ord.ID, ord.EdgeUUID, ev.StationID, ev.Reason, string(ev.PreviousStatus),
		code, cancelledByPerson(ord, code), ord.RecoversOrderID)
	return nil
}

// cancelledByPerson reports whether a cancel was a person's, as the station is
// told it: coded operator_cancelled (an operator's cancel through the station's
// door, an admin's on Core: HandleOrderCancel, engine's CancelOrder) on an order
// returning no other order's bin (recovers_order_id). A person superseding a
// parked recovery with a new Recover cancels it with the same code: one that
// returns an ended order's bin is not a person's; one that returns none reads
// as one, and should reach no station, its row naming none (station-unaware,
// engine's orderCarriedBinDown). Every other code is Core's or the system's: a
// swap partner's unwind, a teardown, the idle rule's send-back.
// PIN: TestCancelledByPerson
func cancelledByPerson(ord *orders.Order, code protocol.TermCode) bool {
	return code == protocol.TermOperatorCancelled && ord.RecoversOrderID == nil
}

// fireResumed hands a parent that left `reshuffling` for `pending` to engine
// wiring, which runs its one acquire at once (engine/wiring.go): it is waiting
// on nothing, and the periodic pass is up to a minute away. The restart's own
// write tells the station the parent left `reshuffling`.
// Scar: dispatch-resume-tells-the-station
func fireResumed(s *LifecycleService, ord *orders.Order, ev Event) error {
	s.emitter.EmitOrderResumed(ord.ID, ord.EdgeUUID, ev.StationID)
	return nil
}

func fireFailed(s *LifecycleService, ord *orders.Order, ev Event) error {
	code := ev.ErrorCode
	if code == "" {
		code = "lifecycle_failed"
	}
	detail := ev.ErrorDetail
	if detail == "" {
		detail = ev.Reason
	}
	s.emitter.EmitOrderFailed(ord.ID, ord.EdgeUUID, ev.StationID, code, detail, ord.RecoversOrderID)
	return nil
}

func fireSkipped(s *LifecycleService, ord *orders.Order, ev Event) error {
	code := ev.ErrorCode
	if code == "" {
		code = "lifecycle_skipped"
	}
	detail := ev.ErrorDetail
	if detail == "" {
		detail = ev.Reason
	}
	s.emitter.EmitOrderSkipped(ord.ID, ord.EdgeUUID, ev.StationID, code, detail)
	return nil
}

func fireFaulted(s *LifecycleService, ord *orders.Order, ev Event) error {
	s.emitter.EmitOrderFaulted(ord.ID, ord.EdgeUUID, ev.StationID, ev.Reason)
	return nil
}

func fireFaultedRecovered(s *LifecycleService, ord *orders.Order, ev Event) error {
	s.emitter.EmitOrderFaultedRecovered(ord.ID, ord.EdgeUUID, ev.StationID, ev.RobotID)
	return nil
}

// MarkFaulted transitions {Dispatched, Acknowledged, InTransit, Staged} to
// Faulted when the fleet reports a transient failure; the grace timer is the
// engine's. ref carries the fleet's own reason when it gave one (the vendor
// code and text off errors[]); usually it gave none. A caller setting any vendor
// field fills ref.Node and ref.Payload too: historyReason defaults those only
// for an empty ref.
func (s *LifecycleService) MarkFaulted(ord *orders.Order, robotID string, ref protocol.TermRef, reason string, tell protocol.OrderUpdate) error {
	return s.transition(ord, StatusFaulted, Event{
		Actor:     "fleet",
		StationID: ord.Requester(),
		Reason:    reason,
		RobotID:   robotID,
		Ref:       ref,
		Tell:      tell,
	})
}

// MarkFaultedRecovered transitions Faulted back to InTransit when the fleet
// recovers within the grace window, so a recovery is recorded as one rather
// than as an ordinary transit. reason carries the dwell ("Recovered after
// 18 s"); ref is copied from the faulted row, so the recovery says what it
// recovered from.
func (s *LifecycleService) MarkFaultedRecovered(ord *orders.Order, robotID string, ref protocol.TermRef, reason string, tell protocol.OrderUpdate) error {
	return s.transition(ord, StatusInTransit, Event{
		Actor:     "fleet",
		StationID: ord.Requester(),
		Reason:    reason,
		RobotID:   robotID,
		Ref:       ref,
		Tell:      tell,
	})
}

// ── Derived status sets (Phase 6) ───────────────────────────────────────

// IsPostDelivery reports whether the bin is at or past the destination node. A
// compound parent reaching Confirmed from Reshuffling never passed Delivered
// and holds no bin, so callers that handle compound parents check
// ParentOrderID first.
func IsPostDelivery(status protocol.Status) bool {
	return status == StatusDelivered || status == StatusConfirmed
}
