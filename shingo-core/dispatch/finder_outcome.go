package dispatch

import "log"

// MapFinderOutcome returns res.Outcome when it is one of the four Outcome
// values, and OutcomeStructural, with a BUG log line, for any other: an
// Outcome added without teaching the consumers then terminal-fails the order
// with a visible code instead of falling into a default arm nobody wrote for
// it. Every switch on a finder outcome should switch on this result
// (PlanningService.disposeSource, Dispatcher.widenSupplyPickups,
// Dispatcher.recalcBuriedNeed, Dispatcher.prepareComplexSteps, the
// fulfillment scanner's fulfill). PIN: TestMapFinderOutcome_UnknownDegradesStructural
func MapFinderOutcome(res SourceResult) Outcome {
	switch res.Outcome {
	case OutcomeFound, OutcomeWait, OutcomeReshuffle, OutcomeStructural:
		return res.Outcome
	default:
		log.Printf("BUG dispatch: unknown finder outcome %d — a new Outcome was added without teaching MapFinderOutcome; failing structural rather than mis-filing", res.Outcome)
		return OutcomeStructural
	}
}
