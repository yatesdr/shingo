package dispatch

import (
	"shingo/protocol"
)

// ComplexPlan is a complex order's resolved step sequence, as the reserve and the
// confirm take it: reserveComplexPlan soft-holds a distinct source bin per pickup
// (reconciling against what the order already holds), and the order's hand
// (handFromComplexPlan) makes them hard. The reserve selects against live state
// from the steps alone.
type ComplexPlan struct {
	// ResolvedSteps is the full step sequence after node resolution. The
	// dispatcher persists this as StepsJSON so HandleOrderRelease can replay
	// per-segment.
	ResolvedSteps []resolvedStep
	// Repointed: the reserve moved a set-down to where its bin's contents go
	// (place_by_contents.go). The caller persists ResolvedSteps, as it does a
	// widened plan.
	Repointed bool
	// InTheWay is the pickup that names where to fetch from (elseFrom) at whose
	// node a bin stands that the leg cannot take and no live move is taking away
	// (Allocator.missPickup): the dispatcher asks for its take-home
	// (askFedPosition) once the reserve is done. nil for none.
	InTheWay *pickupNeed
}

// BuildComplexPlan wraps already-resolved steps as a plan. Pure.
func BuildComplexPlan(steps []resolvedStep) *ComplexPlan {
	return &ComplexPlan{ResolvedSteps: steps}
}

// pickupNeed is one pickup step the plan-time reserve considers: its index in
// the step list (an order_bins row's pick_step), and what the reserve asks of it.
type pickupNeed struct {
	stepIndex int
	step      resolvedStep
	// kind is what the pickup is: a removal (it takes the line's old bin,
	// whatever it is), an empty supply (an Empty-flagged pickup) or a part supply.
	// One value; findAvailableForNeed selects by it.
	kind pickupKind
	// setDown is the node the pickup's carrier is next set down on (its next
	// dropoff), "" when none: the bind asks the height wanted there.
	setDown string
}

// missedPickup is a pickup whose find came back empty, held for missPickup
// until every find of the order has run (reserveComplexPlan).
type missedPickup struct {
	pk          pickupNeed
	nodeHadBins bool
}

// pickupKind is what a pickup fetches.
type pickupKind int

const (
	// pickupPartSupply fetches a carrier of the step's part (the default).
	pickupPartSupply pickupKind = iota
	// pickupEmptySupply fetches an empty carrier (step.Empty).
	pickupEmptySupply
	// pickupRemoval lifts whatever stands on the line (protocol.TakesOld).
	pickupRemoval
)

// complexPickups returns every pickup of steps, the full set the plan-time
// reserve walks: what each is, by its word (Step.Takes) and its Empty flag, and
// where its carrier is next set down.
// PIN: TestComplexPickups_KindAndSetDown
func complexPickups(steps []resolvedStep) []pickupNeed {
	var out []pickupNeed
	for i, s := range steps {
		if s.Action != protocol.ActionPickup {
			continue
		}
		kind := pickupPartSupply
		switch {
		case s.Takes == protocol.TakesOld:
			kind = pickupRemoval
		case s.Empty:
			kind = pickupEmptySupply
		}
		out = append(out, pickupNeed{stepIndex: i, step: s, kind: kind, setDown: nextDropoffResolved(steps, i+1)})
	}
	return out
}
