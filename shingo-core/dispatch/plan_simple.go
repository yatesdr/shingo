package dispatch

import (
	"shingocore/dispatch/plan"
)

// The simple order families as plans: resolvedStep lists over the closed
// pickup/dropoff/wait vocabulary, each a pure function of the resolved
// endpoints, so dispatch branches on plan properties rather than OrderType.
// dispatchToFleetCore builds the plain path's fleet request from
// buildTransportPlan, fleet-equivalent to what the scanner dispatches.
// PIN: TestStage2_MovePlanDifferential_Dispatch

// buildTransportPlan expresses a single-bin transport as the canonical two-step
// plan: the planner's leg shape (plan.TransportLegs).
func buildTransportPlan(sourceNode, deliveryNode string, emptyPickup bool) []resolvedStep {
	return plan.TransportLegs(sourceNode, deliveryNode, emptyPickup)
}

// buildUnloadOnlyPlan is the carried-bin recovery plan: the planner's leg shape
// (plan.UnloadOnlyLegs).
func buildUnloadOnlyPlan(deliveryNode string) []resolvedStep {
	return plan.UnloadOnlyLegs(deliveryNode)
}
