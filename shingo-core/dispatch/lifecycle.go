// lifecycle.go — Order state machine driver.
//
// LifecycleService gains typed methods (CancelOrder, ConfirmReceipt,
// Release, MarkInTransit, MarkStaged, MarkDelivered, Park,
// Dispatch, Fail, BeginReshuffle) that
// follow Derek's existing parameter pattern: caller supplies the loaded
// *orders.Order; the lifecycle validates the transition against
// protocol.validTransitions, persists atomically, then fires actions
// from actionMap.
//
// CancelOrder and ConfirmReceipt preserve their existing public
// signatures (the new typed methods replace the implementations, not the
// public API).
//
// Side effects that need engine-level callbacks (sendToEdge, swap-peer
// unwind, etc.) stay on the EventBus — actions emit events via the
// existing Emitter interface; engine wiring subscribes and reacts. This
// keeps the dispatch package self-contained.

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
// with no code on its row. `queued` is the one place an order rests short of the
// fleet, and the row says why (v4 §2.6; C1.1.5): the caller writes the cause
// first (WriteQueueDetail), then parks.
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

	// A parent back at the ladder's start: a complex parent whose dig finished
	// (ResumeCompound), or a parent whose dig was dissolved (Restart). Neither is
	// waiting on anything, so neither says `queued` (F2). fireResumed hands the
	// parent to engine wiring, which runs its one acquire at once. The station
	// hears each step from its write: `pending` from this one, then `queued`
	// with the cause its park wrote, or `dispatched`. A mirror never told the
	// parent left `reshuffling` refused every later push as an illegal jump
	// (lane-stress 2026-08-11: three robots for a whole soak).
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

	// Failure paths notify engine wiring via the EventBus failure event.
	// Delivered → Failed covers the rare post-delivery failure (crash
	// recovery, late detection of bad delivery). No return order follows a
	// failure (engine/wiring.go: a failed order's bin is not returned).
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

	// One chokepoint: every terminal target releases the order's claims +
	// reservations atomically via TerminalizeOrder; non-terminal targets are a
	// status write that compares and swaps on `from`. Keying on IsTerminal (derived from validTransitions)
	// means a future terminal status can't silently skip release the way the
	// success terminal 'confirmed' used to on the old status switch.
	// THE STATION IS TOLD BY THE WRITE ITSELF: each store write below queues the
	// order.update for the order's station in its own transaction (store
	// queueTellTx), carrying what the row says after the write and what ev.Tell
	// adds. A write that is refused or loses its compare-and-swap writes nothing
	// and tells nothing.
	tell := s.tellOf(ev)
	var err error
	var told orders.Told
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
		var job string
		told, job, won, err = s.db.TerminalizeOrderWithReason(ord.ID, to, detail, s.historyReason(ord, to, ev), tell)
		if err == nil && !won {
			return ConcurrentTransition{OrderID: ord.ID, Expected: from, To: to}
		}
		// A CANCEL STOPS THE JOB ITS ENDING FINDS ON THE ROW (docket B20).
		// CancelOrder stopped the job its caller's copy names before this write,
		// and the CAS is on "still live", not on that copy: a handover's yes that
		// landed after the caller read the order (`dispatched`, naming the job) is
		// ended here, and only this write sees the job. Stopped now, before the
		// actions fire the cancelled event, as the copy's job was. Pinned by
		// TestHandover_ACancelQueuedBehindTheYesStopsTheFleetJob (the wire door),
		// TestCancelOrder_ACancelReadBeforeTheYesStopsTheFleetJob (the UI
		// cancel) and TestHandover_AParentCancelListedBeforeTheYesStopsTheLegsJob
		// (the parent's cascade).
		if err == nil && to == StatusCancelled && job != "" && job != ord.VendorOrderID {
			s.stopFleetJob(job)
		}
	} else {
		detail := ev.Reason
		if detail == "" {
			detail = fmt.Sprintf("%s → %s by %s", from, to, ev.Actor)
		}
		// Compare-and-swap on `from`: the guard above only proves the
		// transition is legal from the status this caller LOADED. Another
		// goroutine may have moved (or terminalized) the order since, and an
		// unconditional write by id would clobber it — CI #497, where a
		// fulfillment tick's queued→sourcing resurrected an order the
		// recovery op had just cancelled.
		var moved bool
		told, moved, err = s.db.UpdateOrderStatusFromWithReason(ord.ID, string(from), string(to), detail, s.historyReason(ord, to, ev), tell)
		if err == nil && !moved {
			return ConcurrentTransition{OrderID: ord.ID, Expected: from, To: to}
		}
	}
	if err != nil {
		return fmt.Errorf("persist %s→%s: %w", from, to, err)
	}
	s.afterTransition(ord, from, to, told, ev)
	return nil
}

// transitionTx is transition's non-terminal write on the caller's transaction,
// for a caller that has to commit the status with other work — acquireHand
// commits slot, bins, lanes and `dispatched` together.
//
// It validates and writes; it does NOT touch ord or run the transition's
// actions, because the caller may still roll back. It returns the function that
// does both, which the caller runs only after its commit succeeds. A 0-row CAS
// is a ConcurrentTransition, exactly as in transition: the order moved under us,
// and the caller rolls back and yields.
func (s *LifecycleService) transitionTx(tx *sql.Tx, ord *orders.Order, to protocol.Status, ev Event) (func(), error) {
	from := ord.Status
	if !protocol.IsValidTransition(from, to) {
		return nil, IllegalTransition{From: from, To: to}
	}
	if protocol.IsTerminal(to) {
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
	told, moved, err := s.db.UpdateOrderStatusFromWithReasonTx(tx, ord.ID, string(from), string(to), detail, s.historyReason(ord, to, ev), s.tellOf(ev))
	if err != nil {
		return nil, fmt.Errorf("persist %s→%s: %w", from, to, err)
	}
	if !moved {
		return nil, ConcurrentTransition{OrderID: ord.ID, Expected: from, To: to}
	}
	return func() { s.afterTransition(ord, from, to, told, ev) }, nil
}

// afterTransition is what a transition does once its write has committed: the
// in-memory order catches up with the row the write read back (its status, its
// robot, the version its station was told), the futility detector sees the step,
// and the transition's actions run.
func (s *LifecycleService) afterTransition(ord *orders.Order, from, to protocol.Status, told orders.Told, ev Event) {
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

	// Futility accounting. Placed here so every write that goes through
	// transition() feeds the detector without a per-caller hook. It is NOT
	// every status write, and never was: OrderService.FailAtomic terminalizes an
	// order with a direct store write, the orders.Create INSERT births a status
	// outright, and the .golangci.yml
	// exclusions.rules carveouts name the rest (see transitions.md, "What
	// bypasses transition()"). Writes on those paths are invisible here.
	s.noteFutility(ord, from, to, ev)

	for _, action := range actionMap[transitionKey{from, to}] {
		if err := action(s, ord, ev); err != nil {
			log.Printf("dispatch: action failed on %s→%s for order %d: %v", from, to, ord.ID, err)
		}
	}
}

// historyReason assembles the typed reason for the order_history row.
//
// Event.ErrorCode and Event.Actor were already being set at every Fail and
// Skip call site and then dropped here — transition() passed only the prose
// detail to the store, so the categories existed in memory and never reached
// disk. This is the thread-through.
//
// On a row into `queued` (IsWaiting) the code is the QUEUE code, not a terminal
// one: the order is not ending, it is waiting, and orders.queue_code is
// overwritten in place so the history row is the only place that reason becomes
// a time series. A door writes the reason while the order is still `pending`
// (SetQueueDetail does not stamp a pending row), and this carries it onto the
// park's row. The park refuses a row with no code (WaitWithoutCause), so a
// `queued` row always has one.
//
// The reference defaults to the order's own node and payload when the call
// site did not set one. That is not a guess — it is the node and payload the
// order is FOR, which is exactly what "no_source_bin" concerns.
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

	// Did THIS order ever get a robot moving? `from` is not enough to answer
	// it — an order can reach a terminal from half a dozen states, and
	// in_transit → staged → cancelled is not futile while
	// queued → cancelled is. Only the history distinguishes them.
	//
	// One indexed EXISTS per terminal. Terminals run ~50/day at a plant and
	// ~242/h at the worst moment on record, so the cost is not a
	// consideration; being wrong about which orders count is.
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

// CancelCause is the machine-readable half of a cancel: WHO ended the order
// and WHY, in the two order_history columns that already exist for exactly
// this and were empty on every cancel until 2026-09-01.
//
// WHY IT IS A PARAMETER AND NOT DERIVED HERE. CancelOrder cannot tell a person
// pressing Terminate from swap_peer.go unwinding a partner leg — both arrive as
// a loaded order and a prose reason — so it wrote Actor: "system:"+stationID
// for both, and the distinction survived only as English in the detail. That is
// not a thing a board or a post-mortem can group by. The call site is the only
// place that knows, so the call site says.
//
// Code is optional and empty is a legitimate answer. ClassifyTermCode buckets a
// coded row and only falls back to reading the prose when the code is empty, so
// stamping a code CHANGES which bucket a cancel lands in. The codes used here
// are the ones that classify the same way the prose already did; the machine
// teardowns whose honest code would move them from cancelled to failed are left
// uncoded on purpose, and that call is noted at each of them.
type CancelCause struct {
	// Code lands in order_history.code. Empty means "no better than the prose",
	// which is where every cancel was before this existed.
	Code protocol.TermCode
	// Actor is the PERSON, when a person did it. Empty means the station itself
	// did it and lands as "system:"+stationID, which is what every cancel used
	// to say whether or not it was true.
	Actor string
}

// CancelOrder transitions any non-terminal status to Cancelled. Cancels
// the vendor order if active, then writes the new status atomically (with
// bin claim release). Caller supplies the loaded order, station ID for
// the emitter, a reason string, and who/why (see CancelCause).
//
// The vendor order stopped first is the one the caller's copy names. A job the
// row names and the copy does not, from a yes that landed after the caller read
// the order, is stopped by the ending itself, which reads the row's job back
// (transition, docket B20).
//
// Signature preserved from Derek's original but for the cause. Internals now go
// through transition().
func (s *LifecycleService) CancelOrder(ord *orders.Order, stationID, reason string, cause CancelCause) {
	if protocol.IsTerminal(ord.Status) {
		// Idempotent: already terminal, nothing to do. Mirrors the
		// behaviour of the previous implementation (which silently
		// no-op'd via the inline terminal check).
		return
	}

	// Cancel the vendor leg first so we don't leave a robot moving for an
	// already-cancelled order. Fleet errors are logged but don't block
	// the local cancellation.
	if ord.VendorOrderID != "" {
		s.stopFleetJob(ord.VendorOrderID)
	}

	actor := cause.Actor
	if actor == "" {
		actor = "system:" + stationID
	}
	if err := s.transition(ord, StatusCancelled, Event{
		Actor:     actor,
		Reason:    reason,
		ErrorCode: string(cause.Code),
		StationID: stationID,
	}); err != nil {
		log.Printf("dispatch: cancel order %d: %v", ord.ID, err)
	}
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

// ConfirmReceipt transitions Delivered → Confirmed with a receipt.
// Idempotent: returns (false, nil) if the order is already completed.
//
// Signature preserved from Derek's original.
func (s *LifecycleService) ConfirmReceipt(ord *orders.Order, stationID, receiptType string, finalCount int64) (bool, error) {
	if ord.CompletedAt != nil {
		s.dbg("delivery receipt: uuid=%s already completed", ord.EdgeUUID)
		return false, nil
	}
	if err := s.transition(ord, StatusConfirmed, Event{
		Actor:     "edge:" + stationID,
		Reason:    fmt.Sprintf("receipt: %s, count: %d", receiptType, finalCount),
		StationID: stationID,
	}); err != nil {
		return false, err
	}
	if err := s.db.CompleteOrder(ord.ID); err != nil {
		return false, fmt.Errorf("complete order %d: %w", ord.ID, err)
	}
	return true, nil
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

// Park moves an order its hand could not take into `queued`: the one place an
// order rests short of the fleet (v4 §2.6). The cause goes on the row FIRST
// (WriteQueueDetail); Park refuses a row with none (WaitWithoutCause), and its
// history row carries the code (historyReason). An order already `queued` is
// left where it is: its new cause, if any, was written by the same door that
// called this, and a wait re-asserted every pass writes nothing.
//
// No action fires on pending → queued. The station is told by the park's own
// write, `queued` with the cause on the row, in the write's transaction (store
// queueTellTx).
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
// it to `dispatched` naming the job, with robotID (the robot the create pinned,
// or none: a robot from an earlier attempt is not this job's), and clears the
// ask and the wait; its history row and the station's tell commit with it
// (store.DB.FleetYes). ConcurrentTransition means the row no longer holds the
// ask: nothing moves a row with an ask open but an ending, so the order ended
// while the fleet was creating its job, and the caller cancels that job.
func (s *LifecycleService) Dispatch(ord *orders.Order, vendorOrderID, robotID, actor string, actions map[string]string) error {
	from := ord.Status
	if !protocol.IsValidTransition(from, StatusDispatched) {
		return IllegalTransition{From: from, To: StatusDispatched}
	}
	ev := Event{Actor: actor, Reason: fmt.Sprintf("vendor order %s created", vendorOrderID),
		RobotID: robotID, PreviousStatus: from}
	told, moved, err := s.db.FleetYes(ord.ID, from, vendorOrderID, robotID, actions, ev.Reason,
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
	s.afterTransition(ord, from, StatusDispatched, told, ev)
	return nil
}

// Fail transitions any non-terminal status to Failed through transition's
// terminal write (store.TerminalizeOrderWithReason), which also releases the
// order's claims and reservations.
func (s *LifecycleService) Fail(ord *orders.Order, stationID, errorCode, detail string) error {
	return s.FailWithRef(ord, stationID, errorCode, detail, protocol.TermRef{})
}

// FailWithRef is Fail with an explicit reference on the terminal row.
//
// Exists for grace expiry. An order that times out was faulted for the whole
// grace window and the fleet may have said why at the start of it; by the time
// the deadline fires the poller has dropped its entry (rds/poller.go) so the
// reason is gone from memory, and the terminal row is the last chance to keep
// it. A failed order that says "gave up after 45m · cannot replan (60011)" is a
// different artifact from one that says it timed out.
//
// An empty ref behaves exactly as before: historyReason fills in the order's own
// node and payload.
//
// The station's tell carries errorCode (protocol.OrderUpdate.ErrorCode): the
// Edge clears a changeover drop on it (engine.handleNodeOrderFailed).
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
	return s.transition(ord, StatusSkipped, Event{
		Actor:       "system:" + stationID,
		Reason:      detail,
		ErrorCode:   errorCode,
		ErrorDetail: detail,
		StationID:   stationID,
	})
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
// buried-bin reshuffle compound finished successfully. The parent is back at
// the ladder's start and gets its one acquire at once (fireResumed): it runs the
// original complex-order resolve+dispatch against the now-accessible source
// slot, and lands on `dispatched` or on `queued` with the cause its park writes.
//
// Distinct method (not parameterized CompleteCompound) because the two
// have different downstream semantics: CompleteCompound terminates the
// parent (lane unlock + EmitOrderCompleted); ResumeCompound hands the
// parent back into the dispatch pipeline. AdvanceCompoundOrder's chapter end
// picks between them on IsCoordinated (a gate-staged parent takes neither).
func (s *LifecycleService) ResumeCompound(ord *orders.Order) error {
	return s.Restart(ord, "reshuffle complete; parent back to pending for its acquire")
}

// Restart moves a compound parent from `reshuffling` back to `pending`: its dig
// finished (ResumeCompound) or was dissolved. It is not waiting on anything, so
// it does not say `queued` (F2); the transition's action runs its one acquire.
//
// ── IT CLEARS THE CAUSE, AND CLEARING IS THE RIGHT WRITE HERE ─────────────
//
// The parent carries whatever cause parked it before the dig — "storage is
// being rearranged", lane-locked, intake-buried. Every one of those describes a
// wait that has now ENDED. Leaving it puts a stale sentence on an order that is
// about to be asked, which is the same lie a blank row tells, told the other way
// round. If the acquire parks the parent again, it writes the real reason.
//
// IT CLEARS BEFORE THE TRANSITION. The transition's action hands the acquire to
// the engine's after queue (engine/wiring.go, the EventOrderResumed subscriber),
// which can run it as soon as the transition returns; if it parks the parent,
// the wait it writes is the parent's real reason, and a clear made after the
// transition could land on top of it.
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

// MarkPending AND MarkReshuffling ARE BOTH DELETED, and the SHAPE is why this
// says so rather than saying nothing: an entry-point write that sets a status as
// an INITIAL value skips transition() and its validity check, and it is exactly
// what a caller reaches for when a transition is refused. The refusal is usually
// right.
//
// MarkPending served three doors that were already AT pending — the INSERT set
// the column — so what it was really for was the history row. orders.Create
// writes that now, in the order's own transaction, for every door including the
// two that never had one. MarkReshuffling served one caller, the synthetic
// restore-blockers parent, and that subsystem is gone; every live path into
// Reshuffling goes through BeginReshuffle, which the transition table allows.

// ── Action implementations ──────────────────────────────────────────────

func fireCompleted(s *LifecycleService, ord *orders.Order, ev Event) error {
	s.emitter.EmitOrderCompleted(ord.ID, ord.EdgeUUID, ev.StationID, ord.RecoversOrderID)
	return nil
}

func fireCancelled(s *LifecycleService, ord *orders.Order, ev Event) error {
	s.emitter.EmitOrderCancelled(ord.ID, ord.EdgeUUID, ev.StationID, ev.Reason, string(ev.PreviousStatus), ord.RecoversOrderID)
	return nil
}

// fireResumed hands a parent that left `reshuffling` for `pending` to engine
// wiring, which runs its one acquire at once (engine/wiring.go, the resume
// handler): the parent is not waiting on anything, and the periodic pass is up
// to a minute away. Where the acquire lands reaches the station from the write
// that put it there; the restart's own write tells it the parent left
// `reshuffling` (lane-stress 2026-08-11: Core walked the parent on to `staged`
// while the Edge sat at `reshuffling`; the board never offered Release and
// three robots stood still for the whole soak).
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

// MarkFaulted transitions {Dispatched,Acknowledged,InTransit,Staged} to Faulted
// when the fleet reports a transient failure. The grace timer is handled by
// the engine wiring layer.
//
// ref carries the FLEET'S OWN REASON when it gave one — the vendor code and
// text off the order's errors[]. It arrives on the status event and was dropped
// here until 2026-08-22, which is why all 730 faulted rows in a 30-day window
// carry the identical detail and a NULL code. It is usually empty: about 94% of
// faulted orders have no errors[] entry, so the absence is the fleet's, not
// ours.
//
// The caller must fill ref.Node and ref.Payload itself when it sets any vendor
// field. historyReason only defaults those two when the ref is EMPTY, so a ref
// carrying just a vendor code would otherwise record why and lose where.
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
// recovers within the grace window.
//
// THIS IS NOW THE RECOVERY PATH. It had no callers: the fleet reporting RUNNING
// mapped to StatusInTransit and went through MarkInTransit, which writes
// "fleet reported in transit" — the same row a normal transit transition
// writes, making a recovery indistinguishable from an order that was never in
// trouble. 706 of 730 faults recover, so that was the common case recording
// nothing about itself.
//
// reason carries the dwell ("Recovered after 18 s"); ref is copied from the
// faulted row so the recovery says what it recovered FROM, which is the only
// place that reason survives once the order is moving again.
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

// IsPostDelivery returns true if the bin is at (or past) the destination
// node. Replaces two inline status checks the engine carried, in its wiring.go
// and orders.go.
//
// Note: a compound parent reaching StatusConfirmed via Reshuffling →
// Confirmed never went through Delivered. A bin was never assigned to the
// parent (children carry bin claims), so IsPostDelivery's "bin at
// destination" semantics don't apply to compound parents in any state.
// Callers that need to handle compound parents specially should check
// ParentOrderID != nil first.
func IsPostDelivery(status protocol.Status) bool {
	return status == StatusDelivered || status == StatusConfirmed
}
