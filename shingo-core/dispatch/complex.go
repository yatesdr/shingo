package dispatch

import (
	"encoding/json"
	"errors"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"strconv"
	"strings"

	"shingo/protocol"
)

// resolvedStep is a step with concrete node names after resolution: the
// planner's plan.Step (the leg shape, B1), under the name every dispatch reader
// of steps_json uses.
type resolvedStep = plan.Step

// The wait kinds, declared with the step they tag (plan/legs.go).
const (
	WaitKindLane    = plan.WaitKindLane
	WaitKindStation = plan.WaitKindStation
	WaitKindVacate  = plan.WaitKindVacate
	WaitKindTurn    = plan.WaitKindTurn
)

// CoreOwnsWaitAt reports whether the wait an order is parked at is CORE's to
// advance: coreOwnsWait over a stored plan, for callers outside this package
// (the hard-release button, www/helpers.go). An
// unreadable plan, or an order parked at no wait, answers FALSE: nothing should
// offer a Core override for a wait it cannot identify.
func CoreOwnsWaitAt(stepsJSON string, waitIndex int) bool {
	if stepsJSON == "" {
		return false
	}
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		return false
	}
	return coreOwnsWait(steps, waitIndex)
}

// coreOwnsWait is THE answer to "whose turn is it at this wait". Every guard
// that keys on the owner asks it and nothing else: the station release refusal
// (HandleOrderRelease), the hard-release button and HardReleaseStagedOrder's own refusal, and the
// owner stationPoint reports to the station.
//
// Two questions, answered by two different things (ruled 2026-10-18):
//   - WHO RELEASES is the wait's stored kind, read by protocol.IsCoreWaitKind:
//     lane and vacate are Core's, station and untagged the station's.
//   - WHAT MUST HOLD FIRST is a held vacate stamp on the wait's next drop: the
//     station released this wait while the bin that drop needs gone still
//     stood on the node, so the station's part is done and the rest is Core's.
//
// A THIRD QUESTION, the table turn's (table_turn.go): the station released this
// wait before the robot's jack table was turned at the node, so Core took the
// release and holds the lift (TurnHeldAt on the wait step). The station's part
// is done here too.
//
// So: a Core kind, the next drop carries a held vacate stamp, or the wait
// carries the turn's held mark. An untagged wait is the station's (protocol.IsStationWaitKind's drain window). An
// unrecognised kind is Core's, as it is on the Edge (protocol.IsCoreWaitKind):
// assertEveryWaitDeclaresAnOwner refuses one before it is persisted, so none
// should reach here, and one that did is held for Core's hard release rather
// than released from a station. Pinned by TestCoreOwnsWait; that nothing
// else reads the held stamp to decide ownership, by
// TestOnlyCoreOwnsWaitReadsTheHeldStamp.
func coreOwnsWait(steps []resolvedStep, waitIndex int) bool {
	w, ok := waitAt(steps, waitIndex)
	if !ok {
		return false
	}
	if protocol.IsCoreWaitKind(w.WaitKind) {
		return true
	}
	if w.TurnHeldAt != nil {
		return true
	}
	return heldVacateAfter(steps, waitIndex) != nil
}

// turnHeldOrTurnWait reports whether the wait at waitIndex is the table turn's
// to release: a turn wait Core inserted, or a station wait whose release Core
// took before the table was turned. It is how the turn's re-driver asks, so
// the held mark has one reader here, beside coreOwnsWait.
func turnHeldOrTurnWait(steps []resolvedStep, waitIndex int) bool {
	w, ok := waitAt(steps, waitIndex)
	return ok && (w.WaitKind == WaitKindTurn || w.TurnHeldAt != nil)
}

// heldVacateAfter is the held vacate stamp on the first drop after wait
// waitIndex, or nil. Read off the plan as stored: a release-time redirect
// (patchRedirectSegments) is not an owner, and a stamp honours only the node it
// names (plan.StampHonoured).
func heldVacateAfter(steps []resolvedStep, waitIndex int) *plan.Vacate {
	seg, _, _ := splitSegment(steps, waitIndex)
	seg = withSetDown(steps, segmentStart(steps, waitIndex), seg)
	for _, s := range seg {
		if s.Action != protocol.ActionDropoff {
			continue
		}
		if st := plan.StampHonoured(s); st != nil && st.HeldAt != nil {
			return st
		}
		return nil
	}
	return nil
}

// coreWaitKind is the kind Core reports for a wait coreOwnsWait answered true
// for: the stored kind when it is a Core kind (lane, vacate, turn, or one this
// build does not know, reported as written), turn for a station wait Core holds
// for the table, and vacate for a station wait Core holds on a vacate stamp.
// Held for both, it is turn: the Edge reads either as Core's, and the row's
// cause says which is outstanding.
func coreWaitKind(w resolvedStep) string {
	if protocol.IsCoreWaitKind(w.WaitKind) {
		return w.WaitKind
	}
	if w.TurnHeldAt != nil {
		return WaitKindTurn
	}
	return WaitKindVacate
}

// claimedBin records which bin was claimed at which pickup step.
type claimedBin struct {
	binID     int64
	stepIndex int
	nodeName  string
}

// ResolutionErrorClass tags every resolver-error shape with the
// disposition complex intake (and simple-retrieve planning) should
// apply. Single classifier replaces the v6-era pair of
// substring-based + sentinel-based detection helpers — see v7 Step 1.
type ResolutionErrorClass int

const (
	// ResolutionOK is the zero value, returned when err == nil.
	ResolutionOK ResolutionErrorClass = iota
	// ResolutionCapacity covers the momentarily-unsourceable NGRP shapes,
	// both directions of a swap: a saturated dropoff group ("no available
	// slot in node group N", "no bin of requested payload in node group N")
	// and a dry empty-fetch pool ("cannot resolve empty in group N", "no
	// empty carrier in group N"). Intake queues the order with
	// queue_reason = err.Error(); the scanner replays when the shortfall clears.
	ResolutionCapacity
	// ResolutionBuried wraps *BuriedError. Intake routes through
	// the reshuffle planner; simple-retrieve planning calls
	// planBuriedReshuffle.
	ResolutionBuried
	// ResolutionStructural wraps *StructuralError — permanent
	// configuration failure (group has no enabled children, or no
	// child accepts the payload). Terminal-fail.
	ResolutionStructural
	// ResolutionTransient covers wrapped DB errors that the
	// resolver surfaces as "list children of N: ...", "get target
	// depth: ...", etc. We treat them as terminal here rather than
	// looping on them — see §3 in the scope doc for the rationale.
	ResolutionTransient
	// ResolutionFatal covers everything else — unknown shape, treat
	// as terminal.
	ResolutionFatal
)

// capacityKind is the typed payload classifyResolutionError returns alongside
// ResolutionCapacity, naming WHICH of the four capacity shapes matched. The four
// shapes split into two operator-facing categories:
//
//   - capacitySlot: a saturated dropoff group ("no available slot in node
//     group") → the order is waiting on a SLOT at its destination.
//   - capacityPayload / capacityBin: the group is missing CONTENTS — a payload
//     bin or an empty carrier → the order is waiting on MATERIAL.
//
// The split is what lets intake/ngrp resolution pick the right queue code
// (waiting_for_slot vs waiting_for_material) without re-sniffing the same
// substrings at the call site.
//
// capacityPayload used to share capacitySlot's branch, which is the F1 defect
// from the 2026-07-20 Springfield study: "no bin of requested payload in node
// group AMR Supermarket" is a MATERIAL shortage in the SUPERMARKET, but it was
// coded waiting_for_slot and rendered "Waiting for a slot at ALN_003" — the
// wrong problem at the wrong node. Every "Waiting for a slot" order on the floor
// that morning was actually this. Splitting the kind changes the recorded
// queue_code for that condition, which is intended.
type capacityKind int

const (
	// capacityUnknown is the zero value — no capacity shape matched.
	capacityUnknown capacityKind = iota
	// capacitySlot: dropoff group has no free slot to drop into.
	capacitySlot
	// capacityPayload: the source group holds no bin of the requested payload.
	capacityPayload
	// capacityBin: empty-fetch pool is dry (no empty carrier available).
	capacityBin
	// capacityEmptiesOnly: the destination group declares a level, which
	// makes it a kanban, and this store carries a payload. Grouped with
	// the capacity shapes because it must reach the SAME disposition they do —
	// queue rather than terminal-fail, and let the group's configured overflow
	// destination catch it at admission. It is not a shortage of anything, so it
	// gets its own kind rather than borrowing capacitySlot's: an operator told
	// "waiting for a slot" would go looking for a full group and find an empty
	// one.
	capacityEmptiesOnly
)

// capacityDetail is the ResolutionCapacity payload: the shape that matched plus
// the context recoverable from the resolver's error text. The resolver returns
// plain fmt.Errorf, so Group and Step are parsed here ONCE rather than re-sniffed
// at each call site — the same reason the kind is returned typed.
type capacityDetail struct {
	Kind capacityKind
	// Group is the node group named by the resolver ("AMR Supermarket").
	// Empty when the message carried no group.
	Group string
	// Step is the zero-based step index of a multi-step order; HasStep says
	// whether it was present, since step 0 is a real step.
	Step    int
	HasStep bool
	// Takers names the members of a loader's group that would take the cart,
	// comma-separated, when the resolver said (binresolver.NoRoomError): the
	// wait is the loader's, and says which to empty.
	Takers string
}

// groupFromResolutionError pulls the node-group name out of a resolver error.
// Both shapes end with the group name:
//
//	"no bin of requested payload in node group AMR Supermarket"
//	"no available slot in node group AMR Supermarket"
//
// The outer wrap ("cannot resolve group X: ...") repeats it, so the LAST
// occurrence is the innermost, most specific one.
func groupFromResolutionError(msg string) string {
	const marker = "node group "
	i := strings.LastIndex(msg, marker)
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(msg[i+len(marker):])
}

// stepFromResolutionError pulls the leading "step N:" index that the complex
// replay path prefixes onto a step failure.
func stepFromResolutionError(msg string) (int, bool) {
	const marker = "step "
	if !strings.HasPrefix(msg, marker) {
		return 0, false
	}
	rest := msg[len(marker):]
	end := strings.IndexByte(rest, ':')
	if end <= 0 {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(rest[:end]))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// classifyResolutionError inspects err and returns the typed class
// plus the typed-payload pointer when the class carries one
// (*BuriedError for ResolutionBuried, *StructuralError for
// ResolutionStructural, capacityKind for ResolutionCapacity). The payload is
// nil for the other classes.
//
// Replaces the v6 pair (isCapacityResolutionError + isBuriedResolutionError)
// with a single decision point so both the complex-intake and the
// simple-retrieve paths route through the same classifier. Buried
// detection uses errors.Is against the ErrBuried sentinel so it
// survives any wrap chain; capacity detection still uses substring
// match against the resolver's stable error shapes (the resolver
// returns plain `fmt.Errorf` for those, with no typed sentinel to
// match), but now ALSO returns a typed kind so callers pick the right
// queue code without re-sniffing the same substrings.
func classifyResolutionError(err error) (ResolutionErrorClass, any) {
	if err == nil {
		return ResolutionOK, nil
	}
	// Typed sentinel / typed wrapper detection first — they're more
	// specific than the substring shapes.
	//
	// The buried and structural arms are the planner's reading
	// (plan.BuriedOrStructural): the picker asks the same two questions of
	// the same errors, so the two cannot disagree.
	if buriedErr, structErr := plan.BuriedOrStructural(err); buriedErr != nil {
		return ResolutionBuried, buriedErr
	} else if structErr != nil {
		return ResolutionStructural, structErr
	}
	if errors.Is(err, ErrBuried) {
		// Sentinel matched but typed extraction failed — treat as
		// fatal rather than crashing.
		return ResolutionFatal, nil
	}
	// Capacity-shaped errors (untyped fmt.Errorf strings from the
	// resolver). resolveStepNode wraps with "cannot resolve group X:
	// <original>" — the substring survives.
	//
	// Two shapes per direction, because a swap has both:
	//   - consume/full retrieve, dropoff into a saturated group:
	//     "no available slot in node group", "no bin of requested payload in node group"
	//   - produce/empty fetch, the "bring a fresh carrier to fill the press" leg
	//     resolving against a momentarily DRY empty pool (resolveStepNode's
	//     step.Empty branch): "cannot resolve empty in group", "no empty carrier in group".
	// Both are sourceable-eventually — an empty returns to the pool, a slot frees —
	// so both QUEUE and retry rather than terminal-reject at intake. The empty pair
	// was missed when the empty-fetch leg was added (0b665a4d, after this classifier
	// already existed for the full pair), so a dry pool aborted produce swaps and
	// half-stranded the press until an operator intervened (2026-07-14 sim run).
	//
	// Still substring-matched, like the rest of this classifier — the resolver
	// returns plain fmt.Errorf for all four with no typed sentinel — but the kind
	// is returned typed so a caller picks its queue code from the kind, not by
	// re-sniffing the message.
	msg := err.Error()
	detail := func(k capacityKind) (ResolutionErrorClass, any) {
		d := &capacityDetail{Kind: k, Group: groupFromResolutionError(msg)}
		d.Step, d.HasStep = stepFromResolutionError(msg)
		var room *binresolver.NoRoomError
		if errors.As(err, &room) {
			d.Takers = strings.Join(room.Takers, ", ")
		}
		return ResolutionCapacity, d
	}
	// The four capacity shapes are the planner's to name (plan.CapacityShape), so
	// the vacated-slot arm, which asks the same question, cannot disagree with
	// this classifier. Most specific first: the empties-only statement is about
	// the same destination as the slot shape, and the group may well have free
	// slots. MATERIAL (the group has room but not the CONTENTS) is kept apart
	// from SLOT — see the capacityKind doc comment (F1).
	switch plan.CapacityShape(err) {
	case plan.CapacityEmptiesOnly:
		return detail(capacityEmptiesOnly)
	case plan.CapacitySlot:
		return detail(capacitySlot)
	case plan.CapacityPayload:
		return detail(capacityPayload)
	case plan.CapacityBin:
		return detail(capacityBin)
	}
	// DB-layer wraps that aren't structural or capacity.
	if strings.Contains(msg, "list children of") ||
		strings.Contains(msg, "get target depth") ||
		strings.Contains(msg, "list lane slots") {
		return ResolutionTransient, nil
	}
	return ResolutionFatal, nil
}

// queueCodeForCapacity maps a typed capacity kind to its operator-facing queue
// code. A slot-shaped capacity error waits on a destination slot; a payload- or
// bin-shaped one waits on MATERIAL. capacityUnknown still parks under
// waiting_for_material (the broader category) so an uncategorized capacity error
// gets a real code rather than rendering empty — but see queueParamsForCapacity,
// which withholds the payload in that case so the sentence does not invent a
// specificity the classifier did not earn.
func queueCodeForCapacity(k capacityKind) protocol.QueueCode {
	switch k {
	case capacitySlot, capacityEmptiesOnly:
		// capacityEmptiesOnly waits on a DESTINATION, not on material: the
		// carrier is in hand and has nowhere to go. Nothing anybody brings to
		// the plant releases it.
		return protocol.QueueWaitingForSlot
	default:
		return protocol.QueueWaitingForMaterial
	}
}

// causeForCapacity gives a classified capacity shape its own queue cause, or
// zero to keep the call site's coarse cause.
//
// ONLY THE NEW SHAPES OVERRIDE. The two call sites write CauseIntakeResolve and
// CauseNGRPResolve — the site's own name for "resolution could not place this",
// which is honest for the shortage shapes, where the group really is short.
// Rewriting those would re-code rows at both plants for no gain. The
// empties-only refusal is a different question with a different answer ("this
// will never fit, look at the overflow"), so it names itself. A loader's group
// with no room for the cart is the loader's wait (B6-21), the one the park
// writes for a named home, CauseLoaderParkNoSlot, saying which members to
// empty (queueParamsForCapacity); it is known by the resolver's takers, which
// no group without a pinned member carries, so no plant group's cause moves.
// The rest are left alone.
func causeForCapacity(d *capacityDetail, siteCause QueueCause) QueueCause {
	switch {
	case d.kindOf() == capacityEmptiesOnly:
		return CauseGroupHoldsEmptiesOnly
	case d.kindOf() == capacitySlot && d.Takers != "":
		return CauseLoaderParkNoSlot
	}
	return siteCause
}

// queueParamsForCapacity builds the sentence params for a classified capacity
// error. It is the single place the F1 location rule is enforced: a payload
// shortage names the GROUP it is short in, never the order's lineside delivery
// node, because the operator has to go look in the group.
//
// For capacityUnknown the payload is deliberately withheld. Classification is
// substring matching over untyped resolver errors, so an unrecognised message is
// a real possibility — and "Waiting for material: SYN-PART06A.06" would be a
// confident claim derived from an unclassified error. It renders "Waiting for
// material" instead (F7).
// payloadCode and deliveryNode come from the order at replay, or from the parsed
// envelope at intake where no order row exists yet — hence plain values rather
// than an *orders.Order.
func queueParamsForCapacity(d *capacityDetail, payloadCode, deliveryNode string) QueueParams {
	if d == nil {
		return QueueParams{}
	}
	p := QueueParams{Step: d.Step, HasStep: d.HasStep}
	switch d.Kind {
	case capacitySlot, capacityEmptiesOnly:
		// A destination-side wait: the group IS the destination here. A
		// loader's group says which members would take the cart (Takers).
		p.Destination = d.Group
		if p.Destination == "" {
			p.Destination = deliveryNode
		}
		p.EmptyOneOf = d.Takers
	case capacityPayload:
		p.Payload = payloadCode
		p.Group = d.Group
	case capacityBin:
		p.Kind = plan.KindEmpty
		p.Group = d.Group
	default: // capacityUnknown — say only what we know.
		p.Group = d.Group
	}
	return p
}

// capacityDetailFrom narrows the ResolutionCapacity payload. Older call sites
// type-asserted a bare capacityKind; the payload is now a *capacityDetail.
func capacityDetailFrom(payload any) *capacityDetail {
	d, _ := payload.(*capacityDetail)
	return d
}

// kindOf is the nil-safe kind accessor for a capacity payload.
func (d *capacityDetail) kindOf() capacityKind {
	if d == nil {
		return capacityUnknown
	}
	return d.Kind
}
