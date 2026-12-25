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
	WaitKindSettle  = plan.WaitKindSettle
)

// CoreOwnsWaitAt reports whether the wait an order is parked at is CORE's to
// advance: coreOwnsWait over a stored plan, for callers outside this package
// (the engineer's release button, www/helpers.go). An unreadable plan, or an
// order parked at no wait, answers FALSE: nothing should offer Core's release
// for a wait it cannot identify.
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

// coreOwnsWait answers whose turn it is at a wait, for every guard that keys
// on the owner (HandleOrderRelease's refusal, HardReleaseStagedOrder's
// refusal, stationPoint). The wait is Core's when its
// stored kind is (protocol.IsCoreWaitKind: lane and vacate; an unrecognised
// kind too, which assertEveryWaitDeclaresAnOwner refuses before persisting),
// when its next drop carries a held vacate stamp, or when it carries the table
// turn's held mark (TurnHeldAt), the settle mark (Settle) or the redirect mark
// (Redirect). Station and untagged waits are the station's.
// PIN: TestCoreOwnsWait
// PIN: TestOnlyCoreOwnsWaitReadsTheHeldStamp
func coreOwnsWait(steps []resolvedStep, waitIndex int) bool {
	w, ok := waitAt(steps, waitIndex)
	if !ok {
		return false
	}
	if protocol.IsCoreWaitKind(w.WaitKind) {
		return true
	}
	if w.TurnHeldAt != nil || w.Settle != nil || w.Redirect != nil {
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
// for the table, settle for one whose release Core holds while it settles or
// whose redirect it holds, and vacate for a station wait Core holds on a vacate
// stamp. Held for both turn and vacate, it is turn: the Edge reads either as
// Core's, and the row's cause says which is outstanding.
func coreWaitKind(w resolvedStep) string {
	if protocol.IsCoreWaitKind(w.WaitKind) {
		return w.WaitKind
	}
	if redirectHeld(w) {
		return WaitKindSettle
	}
	if w.TurnHeldAt != nil {
		return WaitKindTurn
	}
	if w.Settle != nil {
		return WaitKindSettle
	}
	return WaitKindVacate
}

// redirectHeld reports whether the wait carries the redirect mark: Core holds
// it as it holds a settling release (coreWaitKind), and says so in its own
// words (coreHeldRefusal).
func redirectHeld(w resolvedStep) bool { return w.Redirect != nil }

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
	// ResolutionTransient covers wrapped DB errors the resolver surfaces
	// ("list children of N: ...", "get target depth: ..."). They are treated
	// as terminal here rather than looped on.
	ResolutionTransient
	// ResolutionFatal covers everything else — unknown shape, treat
	// as terminal.
	ResolutionFatal
)

// capacityKind is the typed payload classifyResolutionError returns with
// ResolutionCapacity, naming which capacity shape matched, in two
// operator-facing categories:
//   - capacitySlot: a saturated dropoff group, waiting on a slot;
//   - capacityPayload, capacityBin: the group lacks contents (a payload bin, an
//     empty carrier), waiting on material.
//
// The split lets intake and NGRP resolution pick waiting_for_slot or
// waiting_for_material without re-reading the message. A payload shortage is
// material, not a slot: it names the group it is short in.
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

// classifyResolutionError returns the typed class of err and, when the class
// carries one, its payload (*BuriedError for ResolutionBuried, *StructuralError
// for ResolutionStructural, capacityKind for ResolutionCapacity; nil
// otherwise). It is the one decision point for complex intake and the simple
// retrieve. Burial is matched with errors.Is on ErrBuried; capacity by the
// resolver's stable message shapes (plain fmt.Errorf, no sentinel), returned as
// a typed kind.
func classifyResolutionError(err error) (ResolutionErrorClass, any) {
	if err == nil {
		return ResolutionOK, nil
	}
	// The typed sentinel and wrapper first: more specific than the message
	// shapes. Burial and structure are the planner's reading
	// (plan.BuriedOrStructural), so the picker and this cannot disagree.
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
	// Capacity-shaped errors (untyped strings from the resolver; the wrap
	// "cannot resolve group X: <original>" keeps them). Two shapes per
	// direction: a full dropoff group or a payload shortage, and a dry empty
	// pool for a produce swap's fetch. All queue and retry: a slot frees, an
	// empty returns.
	msg := err.Error()
	detail := func(k capacityKind) (ResolutionErrorClass, any) {
		d := &capacityDetail{Kind: k, Group: groupFromResolutionError(msg)}
		d.Step, d.HasStep = stepFromResolutionError(msg)
		var room *binresolver.NoRoomError
		if errors.As(err, &room) {
			d.Takers = room.TakerNames()
		}
		return ResolutionCapacity, d
	}
	// The shapes are the planner's to name (plan.CapacityShape), shared with
	// the vacated-slot arm. Most specific first: the empties-only statement
	// is about the same destination as the slot shape. Material stays apart
	// from slot (capacityKind).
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

// causeForCapacity is a classified capacity shape's queue cause, CauseNGRPResolve
// unless the shape has its own. The empties-only refusal names itself ("this will never fit, look at the overflow"), and a loader's
// group with no room for the cart is CauseLoaderParkNoSlot, naming which
// members to empty (queueParamsForCapacity); the resolver's takers mark it.
func causeForCapacity(d *capacityDetail) QueueCause {
	switch {
	case d.kindOf() == capacityEmptiesOnly:
		return CauseGroupHoldsEmptiesOnly
	case d.kindOf() == capacitySlot && d.Takers != "":
		return CauseLoaderParkNoSlot
	}
	return CauseNGRPResolve
}

// queueParamsForCapacity builds the sentence params for a classified capacity
// error. A payload shortage names the group it is short in, never the order's
// lineside delivery node. For capacityUnknown the payload is withheld: an
// unrecognised message is possible, and naming a payload from it would be a
// confident claim.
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

// partShort is the part a payload shortage is of: the waiting step's own, since a
// tool change carries the old part and waits for the new one, and the order's
// for a step that names none.
// PIN: TestComplexWait_NamesTheWaitingStepsOwnPart
func (d *capacityDetail) partShort(steps []resolvedStep, orderPart string) string {
	if d == nil || !d.HasStep || d.Step >= len(steps) {
		return orderPart
	}
	return resolvedStepPayload(steps[d.Step], orderPart)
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
