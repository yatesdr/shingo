package protocol

// PlacesBinAt reports whether the leg leaves a bin at node when it finishes: a
// dropoff at node with no later pickup from node. The last bin-moving action at
// node decides, so it answers where a bin comes to rest, not where the robot
// ends: an Index Swap's Robot 2 that refills sets the press's bin down and ends
// at the back. Both modules read it as the supply/evac discriminator and as "is
// a carrier coming to node", the Edge over the steps it builds and Core over
// the steps_json it stores. The legs of the Edge's BuildTwoRobotSwapSteps and
// BuildTwoRobotPressIndexSwapSteps, by the claim's RefillBy:
//
//	leg                      | steps                                    | at PRESS | role
//	-------------------------|------------------------------------------|----------|-------
//	two_robot A              | …pickup(STAGE) dropoff(PRESS)            | true     | supply
//	two_robot B              | wait(PRESS) pickup(PRESS) dropoff(OUT)   | false    | evac
//	index R1, clearing_robot | wait(PRESS) pickup(PRESS) dropoff(OUT)   |          |
//	                         |   pickup(IN) dropoff(B)                  | false    | evac
//	index R1, otherwise      | wait(PRESS) pickup(PRESS) dropoff(OUT)   | false    | evac
//	index R2, index_robot    | wait(B) pickup(B) dropoff(PRESS)         |          |
//	                         |   pickup(IN) dropoff(B)                  | true     | supply
//	index R2, otherwise      | wait(B) pickup(B) dropoff(PRESS)         | true     | supply
//
// PIN: TestPlacesBinAt
// PIN: TestIsSupplyOrderInTwoRobotSwap_ClassifiesByPlacedBin
func PlacesBinAt(steps []ComplexOrderStep, node string) bool {
	if node == "" {
		return false
	}
	placed := false
	for _, s := range steps {
		if s.Node != node {
			continue
		}
		switch s.Action {
		case ActionDropoff:
			placed = true
		case ActionPickup:
			placed = false // taken back off; a later dropoff can set it down again
		}
	}
	return placed
}

// OrderPlacesBinAt reports whether a live order leaves a bin at node: a complex
// order by PlacesBinAt over its steps, any other type by its delivery node.
//
// It is keyed on the type, not on whether steps are present: a plain order's
// bin rests at its delivery node whatever plan Core persisted for it, and a
// complex order's delivery node is a display value (on Core its last dropoff:
// the back, for a Robot 2 that refills). Given no steps it answers placing nowhere,
// which Core's CarrierComingTo keeps (its intake refuses a complex order with
// none). The Edge readers shared/comingvectors names each say how they read a
// complex row whose steps they cannot establish; comingvectors pins each one.
func OrderPlacesBinAt(orderType OrderType, steps []ComplexOrderStep, deliveryNode, node string) bool {
	if orderType == OrderTypeComplex {
		return PlacesBinAt(steps, node)
	}
	return node != "" && deliveryNode == node
}
