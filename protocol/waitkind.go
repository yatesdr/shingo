package protocol

import "time"

// Wait kinds: who may advance a wait step. Core and the Edge read the same
// field off the same steps, so the values and the predicate live here once.

// WaitKindStation marks a wait the STATION advances (the operator's RELEASE):
// a swap choreography's wait, a tooling hold. The Edge stamps it on every wait
// it authors.
// PIN: TestEveryEdgeAuthoredWaitIsStamped
const WaitKindStation = "station"

// WaitKindLane marks a wait Core's lane evaluator advances, not a station. Core
// stamps it on the lane waits it splices into a plan.
const WaitKindLane = "lane"

// WaitKindVacate marks a wait Core releases once a named bin has left a named
// node: the vacate fact, read from the lift (bins.last_lift_at) and not from
// the bin's recorded node alone. Core reaches it two ways
// (dispatch.coreOwnsWait): stored on a wait of a plan Core authors, or
// derived, when a station wait's next drop carries a held vacate stamp
// because the station released it before the bin had left. On the wire it is
// what Core tells the station a staged leg is waiting on.
const WaitKindVacate = "vacate"

// WaitKindTurn marks a wait Core releases once the robot's jack table reads a
// node's turn angle: Core inserts it in front of a lift (or a set-down) at a
// node configured to turn the table, sends the turn while the robot stands
// there, and appends the lift when the table is on angle. A station wait Core
// holds the same way, because its release came before the table was turned,
// is reported to the station with this kind too (dispatch.coreOwnsWait). An
// Edge that predates it reads it as Core's, which is right
// (IsCoreWaitKind).
const WaitKindTurn = "turn"

// WaitKindSettle marks a station wait whose release Core took and sent, where
// the fleet did not answer whether it took the segment: Core holds the release
// and asks the fleet again (dispatch.coreOwnsWait), until it settles or Core
// hands it back. Core never stores it as a wait's kind; it reports it only to
// an Edge that asked to be told (OrderRelease.HoldUnsettled). An Edge that
// predates it reads it as Core's (IsCoreWaitKind).
const WaitKindSettle = "settle"

// IsCoreWaitKind reports whether a wait of this kind is Core's to release: a
// lane, vacate, turn or settle wait, and any kind this build does not know.
// Untagged is not: an older Core sends no kind, and the station keeps the
// point it last recorded. It is the complement of IsStationWaitKind.
//
// An unknown kind is Core's because a new kind is added on the side that
// releases it and Core and the Edge deploy at different times: an Edge that
// read a newer Core's kind as its own would offer RELEASE on a leg Core holds,
// where reading it as Core's costs a button that waits for Core's next
// OrderStaged.
// PIN: TestWaitKindsPartition
func IsCoreWaitKind(kind string) bool {
	return !IsStationWaitKind(kind)
}

// IsStationWaitKind reports whether a station may advance a wait of this kind:
// the station kind, and untagged.
//
// Untagged is the drain window, held here alone so it closes in one place: it
// reads as the station's, the default before waits were stamped, so no plan in
// flight changes meaning, and TestEveryEdgeAuthoredWaitIsStamped and
// TestSplice_FenceHoldsOnASplicedPlan fail on a new untagged wait from either
// author. Once the last unstamped order has drained, deleting the `== ""` arm
// makes an untagged wait unowned, refused by both fences.
func IsStationWaitKind(kind string) bool {
	return kind == WaitKindStation || kind == ""
}

// VacateStamp is the vacate stamp on a dropoff: what Core must see leave a
// node before the drop goes. Core writes it on the plans it persists
// (plan.Vacate is this type) and reads it to decide who owns a wait
// (dispatch.coreOwnsWait); it does not cross the wire, and the Edge sees its
// consequence, the kind WaitKindVacate on OrderStaged. It is declared beside
// the wait kinds so the kinds, the ownership predicate and the stamp share one
// home.
// PIN: TestWaitOwnershipIsDeclaredOnce
//
// Partner is 0 on an own-lift grant, which is not held (one robot lifts before
// it drops), and on a home clear's stamps (dispatch.clearDropHeld).
type VacateStamp struct {
	Node    string `json:"node"`
	Bin     int64  `json:"bin"`
	Partner int64  `json:"partner,omitempty"`
	// Kind is "" for the rule's grant and VacateKindSibling for the stamp Core
	// writes at release on a grant's sibling. A sibling stamp admits no drop:
	// plan.PartnerStamp, which the slot claim's partner arm reads, returns a
	// grant and not a sibling stamp.
	Kind string `json:"kind,omitempty"`
	// StampedAt is when the stamp was written, on Core's clock, the clock the
	// lift stamps bins.last_lift_at with; the vacate fact is a lift after it
	// (bins.LeftSince). A partner grant, a held stamp and a home clear's stamps
	// carry it; an own-lift grant, which is not held, carries none.
	StampedAt *time.Time `json:"stamped_at,omitempty"`
	// HeldAt is set when the station released the wait before this drop while
	// the bin still stood on the node. From then the wait is Core's
	// (dispatch.coreOwnsWait) until the bin lifts.
	HeldAt *time.Time `json:"held_at,omitempty"`
}

// VacateKindSibling marks the stamp on a grant's sibling: a leg dropping on a
// node holding a bin its stamped, staged sibling has claimed and will lift.
const VacateKindSibling = "sibling"
