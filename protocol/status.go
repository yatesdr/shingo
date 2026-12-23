package protocol

import (
	"database/sql/driver"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Status is the typed canonical order status. Wraps string so it serializes
// natively over JSON / SQL while gaining compile-time distinction from raw
// strings and other enum-shaped string types (e.g. bin status, ack outcome).
type Status string

// QueueCode is the typed, machine-readable category of why a queued order is
// waiting: the structured companion to the queue_reason sentence, which Core's
// formatter (dispatch FormatQueueSentence) generates from the code and a few
// parameters. So every site that parks an order records the same code for
// the same physical cause, and the floor and analytics GROUP BY queue_code
// instead of parsing prose. The codes are AllQueueCodes. It crosses on
// OrderUpdate and OrderStatusSnapshot (additive: an older Edge ignores it, a
// new Edge with an older Core sees "" and falls back to the sentence); the
// engineer-only cause tag stays on Core.
type QueueCode string

const (
	// QueueWaitingForMaterial: no source bin available right now — waiting on
	// inventory (a payload match, an empty carrier, or a partial of a multi-bin
	// set). Covers finder waits, claim races, dry empty pools, and swap supply
	// holds alike; full-vs-empty and partial-vs-complete are parameters, not
	// separate codes.
	QueueWaitingForMaterial QueueCode = "waiting_for_material"
	// QueueWaitingForSlot: the destination slot is occupied or in-flight — waiting
	// on dropoff capacity (a concrete slot, a saturated node group, or a contended
	// storage reserve).
	QueueWaitingForSlot QueueCode = "waiting_for_slot"
	// QueueStorageRearranging: the source bin is buried or its lane is mid-reshuffle
	// — waiting on storage to be rearranged so the material becomes reachable.
	QueueStorageRearranging QueueCode = "storage_rearranging"
	// QueueWaitingForPartner: a coordinated leg is waiting on the other half of
	// its pair. The pair rule dispatches both legs together, so two sites set
	// it:
	//   - dispatch: the pair's partner has no order row yet (complex_pair.go).
	//   - lane_floor: a dispatched leg parked at its station wait, including the
	//     survivor of a swap whose other half already finished.
	QueueWaitingForPartner QueueCode = "waiting_for_partner"
	// QueueFleetUnavailable: the fleet rejected the dispatch — waiting on the robot
	// system (transient; the order re-queues and retries).
	QueueFleetUnavailable QueueCode = "fleet_unavailable"
	// QueueWaitingForOutside: a swap leg holds for the carrier at a position its
	// cell depends on (a press's outside position): a carrier is coming to that
	// position, or the one standing there is named by a move taking it away.
	// Set by Core's reserve (dispatch reserveHoldingForOutside); the Edge shows
	// WAITING FOR OUTSIDE MATERIAL by the code, not the sentence.
	QueueWaitingForOutside QueueCode = "waiting_for_outside"
)

// Canonical order status constants shared by core and edge.
const (
	StatusPending Status = "pending"
	// StatusSourcing is history only: it is not on the order ladder (the word
	// is the forecast's), no transition enters it, and no Core at or above
	// FloorCore sends it. It stays so old order_history rows render, and so a
	// row that still says it (one an older Edge wrote) is not terminal and can
	// move on. PIN: TestTransitions_NothingEntersSourcing
	StatusSourcing     Status = "sourcing"
	StatusQueued       Status = "queued"
	StatusSubmitted    Status = "submitted"
	StatusDispatched   Status = "dispatched"
	StatusAcknowledged Status = "acknowledged"
	StatusInTransit    Status = "in_transit"
	StatusDelivered    Status = "delivered"
	StatusConfirmed    Status = "confirmed"
	StatusStaged       Status = "staged"
	StatusFaulted      Status = "faulted"
	StatusFailed       Status = "failed"
	StatusCancelled    Status = "cancelled"
	StatusReshuffling  Status = "reshuffling"
	// StatusSkipped is the "the work was not needed" terminal status, distinct
	// from Failed (work attempted and errored) and Cancelled (work aborted by
	// an outside decision), so the operator-facing surface treats it as a
	// no-op, not an alarm. Core skips, for one, a complex order whose pickup
	// nodes hold no bin (DispatchPreparedComplex) and a move whose named bin
	// has left its source (OrderSkipped).
	StatusSkipped Status = "skipped"
)

// IsTerminal reports whether the status has no outgoing transitions.
// Delegates to the package-level function to stay single-source-of-truth.
func (s Status) IsTerminal() bool {
	return IsTerminal(s)
}

// CanTransitionTo reports whether the (s, to) transition is allowed by the
// canonical state machine.
func (s Status) CanTransitionTo(to Status) bool {
	return IsValidTransition(s, to)
}

// String satisfies fmt.Stringer; convenient for log lines and debug output.
func (s Status) String() string {
	return string(s)
}

// Scan implements sql.Scanner for reading from a database column. Accepts
// string or []byte (both are common across drivers); NULL becomes the empty
// Status. It does not validate the value against AllStatuses(), so rows of a
// retired status still load; validation belongs at write time (the
// LifecycleService).
func (s *Status) Scan(v any) error {
	return ScanEnumNamed(s, v, "protocol.Status.Scan")
}

// Value implements driver.Valuer for writing to a database column.
func (s Status) Value() (driver.Value, error) {
	return ValueEnum(s)
}

// AllStatuses returns every status defined in this module, used by
// table-driven tests that exhaustively cover the (from, to) matrix.
func AllStatuses() []Status {
	return []Status{
		StatusPending, StatusSourcing, StatusQueued, StatusSubmitted,
		StatusDispatched, StatusAcknowledged, StatusInTransit, StatusStaged,
		StatusDelivered, StatusConfirmed, StatusFaulted, StatusFailed, StatusCancelled,
		StatusReshuffling, StatusSkipped,
	}
}

// AllQueueCodes returns every queue code defined in this module. Used by the
// formatter's exhaustiveness test (walk every code through the formatter so an
// unhandled code is a test failure, not a silent default) and by readers that
// enumerate the analytic dimension. The empty string is intentionally NOT a
// member — it means "no code / pre-schema row", not a real category.
func AllQueueCodes() []QueueCode {
	return []QueueCode{
		QueueWaitingForMaterial,
		QueueWaitingForSlot,
		QueueStorageRearranging,
		QueueWaitingForPartner,
		QueueFleetUnavailable,
		QueueWaitingForOutside,
	}
}

// TermCode is the typed reason an order reached a terminal status, the
// terminal-side counterpart to QueueCode: the persisted vocabulary both
// services share, with QueueCode's exhaustiveness (AllTermCodes), so a reader
// classifies by code rather than by matching words in a prose sentence. The
// string values are a persisted, compared contract: renaming a constant is
// safe, changing the string it holds reclassifies history.
type TermCode string

const (
	// TermNoSourceBin: nothing could be found to source from. The code alone
	// says little; the reference (order_history.ref, TermRef) says where.
	TermNoSourceBin TermCode = "no_source_bin"
	// TermGraceTimeout: the fleet reported FAILED and the grace period expired
	// without recovery.
	TermGraceTimeout TermCode = "grace_timeout"
	// TermNoPayload: the order carried no payload code to resolve.
	TermNoPayload TermCode = "no_payload"
	// TermNoBin: no bin matched the request.
	TermNoBin TermCode = "no_bin"
	// TermNoStorage: no storage destination could be resolved.
	TermNoStorage TermCode = "no_storage"
	// TermNoShuffleSlot: a reshuffle had nowhere to park the blocking bins.
	TermNoShuffleSlot TermCode = "no_shuffle_slot"
	// TermMissingSource: the request named no source and none could be derived.
	TermMissingSource TermCode = "missing_source"
	// TermInvalidNode: a named node does not exist or is not usable.
	TermInvalidNode TermCode = "invalid_node"
	// TermSameNode: source and destination resolved to the same node.
	TermSameNode TermCode = "same_node"
	// TermNodeError: a node lookup or state read failed.
	TermNodeError TermCode = "node_error"
	// TermClaimFailed: the bin or slot claim lost its race and did not recover.
	TermClaimFailed TermCode = "claim_failed"
	// TermLaneLocked: the lane was held by another order and stayed held.
	TermLaneLocked TermCode = "lane_locked"
	// TermReadFailed: a read Core needed did not answer. Transient — the planner
	// parks and retries — so it is not expected on a terminal row; declared here
	// because every planning code is bound to this vocabulary. A node that is
	// genuinely absent is TermInvalidNode, and the two must not be confused: one
	// is a database hiccup, the other is a human's job to fix.
	TermReadFailed TermCode = "read_failed"
	// TermBlockerClaimed: a bin a dig had to move was claimed by an order outside
	// the compound. Congestion — the planner treats it as transient and parks —
	// so it is not expected on a terminal row; declared here because every
	// planning code except the loader one is bound to this vocabulary, and a
	// future terminal path for it must not have to invent a string.
	TermBlockerClaimed TermCode = "blocker_claimed"
	// TermReshuffleError: reshuffle planning failed structurally.
	TermReshuffleError TermCode = "reshuffle_error"
	// TermStructural: the request is malformed in a way retrying cannot fix.
	TermStructural TermCode = "structural"
	// TermUnknownType: no planner is registered for the order type.
	TermUnknownType TermCode = "unknown_type"
	// TermAbandoned: the system gave up on an order that waited past its
	// window: the Edge's idle rule (OrderCancel.Actor = CancelActorEdge), which
	// sends back robots parked at a line that has counted nothing for its hour;
	// or Core, on a send home the fleet would not take (dispatch's
	// redriveRedirectOrder).
	TermAbandoned TermCode = "abandoned"
	// TermOperatorCancelled: a human cancelled it. Deliberate, not a failure.
	TermOperatorCancelled TermCode = "operator_cancelled"
	// TermPeerTerminal: a swap sibling died and this leg was unwound with it.
	TermPeerTerminal TermCode = "peer_terminal"
	// TermNotNeeded: the work turned out to be unnecessary: the skip case
	// (every pickup node was already empty), and a changeover's act, which
	// cancels the orders the changeover makes unnecessary (ChangeoverOrders).
	TermNotNeeded TermCode = "not_needed"
	// TermBinDugAway: a dig took the bin a hand-placed order was pointed at. It
	// is not TermClaimFailed or TermStructural: nothing raced and nothing is
	// malformed. A person named a bin at a Core door, a positional blocker made
	// that bin non-negotiable, and Core does not re-aim a person's instruction
	// at a different bin, so the order ends for the person to decide; the
	// detail names the bin and where the dig parked it.
	TermBinDugAway TermCode = "bin_dug_away"
	// TermPartnerRefused: Core refused this leg's pair partner at intake, so the
	// pair can never be whole and this leg cannot go alone. The detail carries the
	// partner's own refusal. It is a failure and not TermPeerTerminal's unwind:
	// the refused partner has no Core row, so this leg is the only row the event
	// leaves, and classing it as deliberate would hide it.
	TermPartnerRefused TermCode = "partner_refused"
)

// AllTermCodes returns every terminal code defined in this module, for the
// exhaustiveness tests that walk each one through a classifier. The empty
// string is not a member: it means "no code", a row written before the column.
func AllTermCodes() []TermCode {
	return []TermCode{
		TermNoSourceBin,
		TermGraceTimeout,
		TermNoPayload,
		TermNoBin,
		TermNoStorage,
		TermNoShuffleSlot,
		TermMissingSource,
		TermInvalidNode,
		TermSameNode,
		TermNodeError,
		TermClaimFailed,
		TermLaneLocked,
		TermReadFailed,
		TermBlockerClaimed,
		TermReshuffleError,
		TermStructural,
		TermUnknownType,
		TermAbandoned,
		TermOperatorCancelled,
		TermPeerTerminal,
		TermNotNeeded,
		TermBinDugAway,
		TermPartnerRefused,
	}
}

// ValidTermCode reports whether c is a defined terminal code. The empty string
// is valid — it means "uncoded", which every row written before the column
// existed is.
func ValidTermCode(c TermCode) bool {
	if c == "" {
		return true
	}
	for _, v := range AllTermCodes() {
		if c == v {
			return true
		}
	}
	return false
}

// TermRef is what a reason concerns: VDA 5050's errorReferences idea. A code
// is a category ("no_source_bin"); the reference makes it a job ("at
// PLN_01.R1 for SYN-PART07A.06"). Named for terminal rows, it rides queued
// and faulted history rows too, through Core's historyReason, because "where"
// explains a wait as well as an ending. Core stores it as JSONB, so
// starvation by cause is a GROUP BY (ref->>'payload'), not a LIKE over prose.
type TermRef struct {
	// Node is the process / delivery node the reason concerns, dot-named.
	Node string `json:"node,omitempty"`
	// Payload is the part number that could not be sourced, delivered or found.
	Payload string `json:"payload,omitempty"`
	// Peer is the sibling order whose fate caused this one — swap legs unwound
	// together, reshuffle children abandoned with their parent.
	Peer int64 `json:"peer,omitempty"`
	// VendorCode is the fleet's own numeric reason, as RDS reported it on the
	// ORDER (OrderDetail.Errors[].Code) — not a robot's standing alarm, which
	// is a different stream and is background rather than cause. Zero means the
	// fleet gave no reason, the common case for a faulted order. A reference,
	// not a category: there is no typed vocabulary for it, and
	// order_history.code stays empty on faulted rows; classify at read time on
	// ref->>'vendor_code'.
	VendorCode int `json:"vendor_code,omitempty"`
	// VendorDesc is the fleet's text for VendorCode, stored as received, with
	// no translation table.
	VendorDesc string `json:"vendor_desc,omitempty"`
	// Detail is free text for the cases the fields above do not cover.
	// Deliberately last and deliberately optional: anything that ends up here
	// repeatedly is a missing field, not a place to put prose.
	Detail string `json:"detail,omitempty"`
}

// Empty reports whether the reference carries nothing worth storing.
func (r TermRef) Empty() bool {
	return r.Node == "" && r.Payload == "" && r.Peer == 0 &&
		r.VendorCode == 0 && r.VendorDesc == "" && r.Detail == ""
}

// String renders the reference the way the design writes it — the form that
// belongs in a log line beside the code:
//
//	node=PLN_01.R1, payload=SYN-PART07A.06
func (r TermRef) String() string {
	parts := make([]string, 0, 6)
	if r.Node != "" {
		parts = append(parts, "node="+r.Node)
	}
	if r.Payload != "" {
		parts = append(parts, "payload="+r.Payload)
	}
	if r.Peer != 0 {
		parts = append(parts, "peer="+strconv.FormatInt(r.Peer, 10))
	}
	if r.VendorCode != 0 {
		parts = append(parts, "vendor="+strconv.Itoa(r.VendorCode))
	}
	if r.VendorDesc != "" {
		parts = append(parts, "vendor_desc="+r.VendorDesc)
	}
	if r.Detail != "" {
		parts = append(parts, r.Detail)
	}
	return strings.Join(parts, ", ")
}

// ─── The fault sentence ───────────────────────────────────────────────────

// FaultPhase selects which fault sentence to render: a faulted order is live,
// and then it either recovered or Core gave up on it. The times alone cannot
// tell the last two apart (both are a faulted row followed by something
// else); which transition fired does.
type FaultPhase string

const (
	// FaultPhaseLive is a faulted order that is still faulted: the robot may
	// yet recover it and an operator may yet finish or cancel it. Renders
	// "Replanning" or "Fault" (FormatFaultSentence).
	FaultPhaseLive FaultPhase = "live"
	// FaultPhaseRecovered is the history row written when the fleet reports the
	// order moving again.
	FaultPhaseRecovered FaultPhase = "recovered"
	// FaultPhaseGaveUp is the terminal row written when the grace window closes
	// with the order still faulted.
	FaultPhaseGaveUp FaultPhase = "gave_up"
)

// FormatFaultSentence renders the operator-visible sentence for a faulted
// order, the one place the wording lives: Core writes it as a faulted order's
// detail (engine wiring_vendor_status.go), and BuildFaultLine builds the
// orders boards' fault line from it. It renders the static part only: the live
// durations tick in the browser from data-since / data-until, so it takes no
// deadline, while the recovered and gave-up phases carry their settled
// duration. No sentence for a live order contains "fail" in any form: the
// order can still recover, and the word belongs to the failed badge. notice is
// the caller's now-since >= config FaultNoticeAfter (protocol reads no config).
// PIN: TestFormatFaultSentence_NeverSaysFailAboutALiveOrder
func FormatFaultSentence(phase FaultPhase, ref TermRef, since, now time.Time, notice bool) string {
	switch phase {
	case FaultPhaseRecovered:
		return "Recovered after " + FormatDuration(faultElapsed(since, now))
	case FaultPhaseGaveUp:
		return joinFaultParts("Gave up after "+FormatDuration(faultElapsed(since, now)), vendorReason(ref))
	case FaultPhaseLive:
		// Under the threshold this is a replan, and a replan is not a fault an
		// operator should walk toward. The vendor reason is withheld with the
		// word: "cannot replan (60011)" beside "Replanning" reads as a
		// contradiction, and at 14 seconds it is not yet true.
		if !notice {
			return "Replanning"
		}
		return joinFaultParts("Fault", vendorReason(ref))
	default:
		return ""
	}
}

// vendorReason renders the fleet's own words for the fault, or "" when it gave
// none (the common case), as received: the vendor's values are already
// sentences, and no mapping table is kept for them. Not lower-cased: RDS text
// carries node names ("... target [PLN_05]"), which a case-sensitive search
// must find and which Core's engine.fleetStopReason spells as received. The
// code rides in parentheses, the thing a plant quotes to the vendor.
// PIN: TestFormatFaultSentence
func vendorReason(ref TermRef) string {
	desc := strings.TrimSpace(ref.VendorDesc)
	switch {
	case desc != "" && ref.VendorCode != 0:
		return desc + " (" + strconv.Itoa(ref.VendorCode) + ")"
	case desc != "":
		return desc
	case ref.VendorCode != 0:
		// A code with no text still names the thing to look up.
		return "fleet code " + strconv.Itoa(ref.VendorCode)
	}
	return ""
}

// faultElapsed is now-since, floored at zero and rounded to the second. A
// negative elapsed means the two clocks disagree, not that the fault is in the
// future, and "-3 s" on the floor reads as a bug in the page.
func faultElapsed(since, now time.Time) time.Duration {
	if since.IsZero() || now.IsZero() {
		return 0
	}
	d := now.Sub(since)
	if d < 0 {
		return 0
	}
	return d.Round(time.Second)
}

// joinFaultParts joins the sentence's clauses with the middot the rest of the
// UI uses, skipping the ones that are absent so a missing vendor reason never
// leaves a dangling separator.
func joinFaultParts(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, " · ")
}

// ─── Status set predicates ────────────────────────────────────────────────
//
// These predicates classify statuses by intent, so callers (SQL filters,
// Go-side branches, dashboard filters) ask one rather than hand-enumerate a
// status list, and a new status is classified into each on purpose (the
// drift tests in status_test.go). IsTerminal lives in types.go because it
// derives from the state-machine table; these express application semantics
// (vendor and dispatcher lifecycle) the transition graph alone does not give.

// IsFailureTerminal reports whether the status represents an unsuccessful
// terminal outcome — work was attempted or aborted and ended badly.
// Excludes Confirmed (successful completion) and Skipped (deliberate
// no-op, the work was never needed). Used by anomaly detection that
// distinguishes "operator should look at this" from "this is done."
func IsFailureTerminal(s Status) bool {
	return s == StatusCancelled || s == StatusFailed
}

// IsFailureTerminal is the method form; delegates to the package function.
func (s Status) IsFailureTerminal() bool { return IsFailureTerminal(s) }

// IsVendorActive reports whether the fleet vendor has the order and is
// actively working on it. The order has crossed from Core's planning
// space into the floor-execution space. Used by adapter-poll filters
// and capacity gates that key on "is the robot touching this right now."
func IsVendorActive(s Status) bool {
	return s == StatusDispatched || s == StatusInTransit || s == StatusStaged
}

// IsVendorActive is the method form.
func (s Status) IsVendorActive() bool { return IsVendorActive(s) }

// IsVendorTracked reports whether the fleet still holds this order and Core
// keeps watching it: IsVendorActive plus faulted. A faulted order is not
// being touched, but Core still waits on it, and its grace period runs only
// while the poller watches it; this is the set the boot re-registers with the
// tracker. Every status that blocks a changeover is in it, since a block
// nothing polls is one nothing can clear.
// PIN: TestBlockingStatusesAreTracked
func IsVendorTracked(s Status) bool {
	return IsVendorActive(s) || s == StatusFaulted
}

// IsVendorTracked is the method form.
func (s Status) IsVendorTracked() bool { return IsVendorTracked(s) }

// IsPreDispatch reports whether the order is still in Core's planning
// space and has not yet been sent to the fleet vendor. Used by
// source-reference guards that need to know "would re-parenting this
// node break a not-yet-dispatched order." Pending and queued are the two
// places an order rests before the fleet; a `sourcing` row is history.
func IsPreDispatch(s Status) bool {
	return s == StatusPending || s == StatusQueued
}

// IsPreDispatch is the method form.
func (s Status) IsPreDispatch() bool { return IsPreDispatch(s) }

// IsAcquiring reports whether the order may be asked to acquire: born and not yet
// tried (`pending`), or tried and waiting (`queued`). It is the fulfillment
// scanner's population and the question "may I still try this order" at every
// door that dispatches one. Every order is born pending; acquiring is the act
// between pending and dispatched, not a stored status. Not "is it waiting": a
// cause on a pending order describes nothing yet (IsWaiting).
// PIN: TestAcquiringStatusSQLListIsByteUnchanged
func IsAcquiring(s Status) bool {
	return s == StatusPending || s == StatusQueued
}

// IsAcquiring is the method form.
func (s Status) IsAcquiring() bool { return IsAcquiring(s) }

// IsWaiting reports whether a cause on the order describes a wait going on now:
// the order was asked, could not get its whole hand, and rests in `queued` with
// the cause on its row. Readers that decide whether a wait is told, kept or
// shown should ask this, not IsAcquiring. PIN: TestIsWaitingIsQueued
func IsWaiting(s Status) bool {
	return s == StatusQueued
}

// IsWaiting is the method form.
func (s Status) IsWaiting() bool { return IsWaiting(s) }

// CanHoldWait reports whether an order in this status can be waiting on
// something right now: whether a queue reason on it can still be true. It is
// wider than IsAcquiring: a robot parked at a lane's mark or a station wait is
// `staged`, a compound parent whose chapter stopped is `reshuffling`, and a
// dig leg holding in place is `pending`. Every other non-terminal status is
// an order that is moving (or faulted, with its own fault line). Core's store
// clears the queue columns when an order leaves this set, so the live column
// answers "waiting for what now"; the history row keeps each wait's code.
func CanHoldWait(s Status) bool {
	switch s {
	case StatusQueued, StatusPending, StatusStaged, StatusReshuffling:
		return true
	}
	return false
}

// IsRuntimeStuckCandidate reports whether an order whose updated_at is far in
// the past should be flagged as runtime-stuck, for reconciliation's
// stuck-order detector. It excludes faulted (its grace period ends it),
// delivered (waits for an operator's confirm) and reshuffling (a compound
// parent with its own watchdog). A flag means a person should look, nothing
// more: Core cancels no order on a timer, and a queued order waiting on
// material should be flagged, not cancelled, since the need is still real and
// a replenishment would recreate it. An unfillable demand is one quiet row
// holding a window, and this flag is what says so.
// PIN: TestAcquiringStatusesRaiseAnAnomaly
func IsRuntimeStuckCandidate(s Status) bool {
	switch s {
	case StatusPending, StatusQueued, StatusSubmitted,
		StatusAcknowledged, StatusDispatched, StatusInTransit, StatusStaged:
		return true
	}
	return false
}

// IsRuntimeStuckCandidate is the method form.
func (s Status) IsRuntimeStuckCandidate() bool { return IsRuntimeStuckCandidate(s) }

// IsOperatorVisible was deleted: each surface spells its own window (Edge's is operatorWindowSQL).

// ─── Changeover-start classification ─────────────────────────────────────
//
// A changeover does not start while live choreography is still running at a
// node it touches: narrower than !IsTerminal, wider than "in flight". Each
// status's answer is ChangeoverStartActionFor's.

// BlocksChangeoverStart reports whether an order in this status must reach a
// terminal state before a changeover may start at a node it touches: the
// fleet has it (dispatched, in_transit, and staged, which holds still
// mid-handshake), or it faulted while holding, so its bin's place is unknown.
// Cancelling such an order could strand the carrier the changeover's own legs
// wait for. Pending, queued, submitted, acknowledged and reshuffling hold no
// carrier and are cancelled; delivered passes (only the operator's confirm is
// outstanding, and the changeover does not confirm for it). It is defined
// through the classifier so the gate and the cancel sweep read one source.
// PIN: TestCancelledStatusesCannotBeHoldingABin
func BlocksChangeoverStart(s Status) bool {
	return ChangeoverStartActionFor(s) == ChangeoverStartBlock
}

// BlocksChangeoverStart is the method form.
func (s Status) BlocksChangeoverStart() bool { return BlocksChangeoverStart(s) }

// ChangeoverStartAction is what changeover initiation does about an order in a
// given status. Exactly one value applies to every status, and the zero value
// means "nobody has decided" — which is what makes the exhaustiveness test
// possible (see ChangeoverStartActionFor).
type ChangeoverStartAction uint8

const (
	// ChangeoverStartUnclassified is the zero value and is never a legitimate
	// answer. It exists so that a status added to the enum without a decision
	// here fails a test instead of silently acquiring whichever behaviour the
	// fallthrough happened to give it.
	ChangeoverStartUnclassified ChangeoverStartAction = iota
	// ChangeoverStartCancel: the order is cancelled at changeover initiation.
	ChangeoverStartCancel
	// ChangeoverStartBlock: the changeover refuses to start until it clears.
	ChangeoverStartBlock
	// ChangeoverStartPass: neither cancelled nor blocking. Left alone.
	ChangeoverStartPass
)

func (a ChangeoverStartAction) String() string {
	switch a {
	case ChangeoverStartCancel:
		return "cancel"
	case ChangeoverStartBlock:
		return "block"
	case ChangeoverStartPass:
		return "pass"
	default:
		return "unclassified"
	}
}

// ChangeoverStartActionFor classifies one status for changeover initiation:
// an explicit switch over every status, so a new one falls to default,
// unclassified, not into the pass set by accident. The block gate, the
// cancel sweep, SEND BACK and START's SEND BACK step all call it (shingo-edge
// domain.SendBackLine, engine CancelSendBack and sendBackAtStart). Submitted
// and acknowledged sit between pending and queued, before a robot holds a
// bin, and are cancelled. So is reshuffling: the Edge's row reads it while
// Core digs, the parent is pre-fleet for its own carrier, and Core's cancel
// cascade ends its unlifted dig legs (a lifted one finishes storing).
// PIN: TestChangeoverStartActionIsExhaustive
// PIN: TestAcknowledgedAndSubmittedAreCancelledNotBlockedAndNotIgnored
// PIN: TestReshufflingIsCancelledAtChangeoverStart
func ChangeoverStartActionFor(s Status) ChangeoverStartAction {
	switch s {
	case StatusPending, StatusSubmitted, StatusAcknowledged, StatusSourcing, StatusQueued, StatusReshuffling:
		// Pre-fleet for the order's own carrier: nothing carries a bin for any
		// of these, so cancelling cannot strand a changeover (that begins at
		// dispatched). `sourcing` stays for a row an older Edge wrote.
		return ChangeoverStartCancel
	case StatusDispatched, StatusInTransit, StatusStaged, StatusFaulted:
		return ChangeoverStartBlock
	case StatusDelivered:
		return ChangeoverStartPass
	case StatusConfirmed, StatusCancelled, StatusFailed, StatusSkipped:
		// Terminal. There is nothing to cancel and nothing to wait for.
		return ChangeoverStartPass
	default:
		return ChangeoverStartUnclassified
	}
}

// ─── SQL projectors ──────────────────────────────────────────────────────
//
// Each predicate above has a matching SQL list helper that returns the
// comma-separated quoted status values for which it is true, for splicing
// into a `status IN (...)` or `NOT IN (...)` clause; the splice is safe, the
// values come from the Status enum. Each list is built once at package init
// from AllStatuses() and sorted, so drift tests pin its exact string:
//
//     fmt.Sprintf(`... WHERE status IN (%s) ...`, protocol.TerminalStatusSQLList())
//     fmt.Sprintf(`... WHERE status NOT IN (%s) ...`, protocol.TerminalStatusSQLList())

var (
	terminalStatusSQLList              = buildStatusSQLList(IsTerminal)
	nonTerminalStatusSQLList           = buildStatusSQLList(func(s Status) bool { return !IsTerminal(s) })
	failureTerminalStatusSQLList       = buildStatusSQLList(IsFailureTerminal)
	vendorActiveStatusSQLList          = buildStatusSQLList(IsVendorActive)
	vendorTrackedStatusSQLList         = buildStatusSQLList(IsVendorTracked)
	preDispatchStatusSQLList           = buildStatusSQLList(IsPreDispatch)
	acquiringStatusSQLList             = buildStatusSQLList(IsAcquiring)
	waitingStatusSQLList               = buildStatusSQLList(IsWaiting)
	canHoldWaitStatusSQLList           = buildStatusSQLList(CanHoldWait)
	runtimeStuckCandidateStatusSQLList = buildStatusSQLList(IsRuntimeStuckCandidate)
)

// StatusSQLList returns the quoted, sorted status values pred holds for, for
// a consumer whose population is its own and that the named projectors above
// do not spell (soakstat's stall checker splits the non-terminal statuses
// into three progress kinds). It derives the set from the enum, so a new
// status is not left out of a hand-typed list. It returns "" when nothing
// matches, which a caller splicing it into `status IN (%s)` must handle:
// `IN ()` is a syntax error.
func StatusSQLList(pred func(Status) bool) string { return buildStatusSQLList(pred) }

// buildStatusSQLList walks every known status, filters by the predicate,
// quotes each value, and joins with commas. Sorted lex for deterministic
// output so drift tests (status_test.go) can pin the exact string form.
func buildStatusSQLList(pred func(Status) bool) string {
	var parts []string
	for _, s := range AllStatuses() {
		if pred(s) {
			parts = append(parts, "'"+string(s)+"'")
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// TerminalStatusSQLList returns 'cancelled','confirmed','failed','skipped'.
// Use in `status IN (TerminalStatusSQLList())` or its NOT IN inverse.
func TerminalStatusSQLList() string { return terminalStatusSQLList }

// NonTerminalStatusSQLList returns every status that is not terminal.
// Provided as a positive form for queries that read more naturally as
// `status IN (...)` than `NOT IN (...)`. Most callers want the negation
// of TerminalStatusSQLList and should use that with NOT IN instead;
// this helper exists for the handful of cases where positive-form IN
// is clearer.
func NonTerminalStatusSQLList() string { return nonTerminalStatusSQLList }

// FailureTerminalStatusSQLList returns 'cancelled','failed'.
// Use for anomaly detection that wants "the operator should look at
// this" rather than the broader "this is done."
func FailureTerminalStatusSQLList() string { return failureTerminalStatusSQLList }

// VendorActiveStatusSQLList returns 'dispatched','in_transit','staged'.
// Use for vendor-side polling filters and floor-execution capacity gates.
func VendorActiveStatusSQLList() string { return vendorActiveStatusSQLList }

// VendorTrackedStatusSQLList returns 'dispatched','faulted','in_transit','staged'
// — the orders the fleet still holds, which the poller must keep watching.
func VendorTrackedStatusSQLList() string { return vendorTrackedStatusSQLList }

// PreDispatchStatusSQLList returns 'pending','queued'.
// Use for source-reference guards (re-parent, delete, rename a node
// referenced by not-yet-dispatched orders).
func PreDispatchStatusSQLList() string { return preDispatchStatusSQLList }

// AcquiringStatusSQLList returns 'pending','queued' — the fulfillment scanner's
// population. Use in `status IN (AcquiringStatusSQLList())`.
func AcquiringStatusSQLList() string { return acquiringStatusSQLList }

// WaitingStatusSQLList returns 'queued' — the orders whose cause describes a wait
// going on now.
func WaitingStatusSQLList() string { return waitingStatusSQLList }

// CanHoldWaitStatusSQLList returns 'pending','queued','reshuffling','staged' —
// the statuses in which a queue reason can still be live.
func CanHoldWaitStatusSQLList() string { return canHoldWaitStatusSQLList }

// RuntimeStuckCandidateStatusSQLList returns the non-terminal subset
// that should be watched for stale updated_at — excludes faulted,
// delivered, reshuffling per the predicate's doc.
func RuntimeStuckCandidateStatusSQLList() string { return runtimeStuckCandidateStatusSQLList }
