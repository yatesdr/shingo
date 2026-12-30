// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.

package engine

import "shingocore/store/nodes"

// stampContainmentArrival is the divert path's arrival stamp. The divert
// (dispatch's placeForContainment) re-points an FG delivery to the payload's
// containment destination at dispatch time, and every anti-resourcing rule
// keys on bins.quality_hold, so an unstamped diverted bin is to the sourcing
// engine just another full one, which the plant-wide fallback
// (FindSourceFIFO) would hand back to production. Called after every arrival
// (delivery, the completion net, the intermediate store): the divert may move
// an interior drop. A failure logs and returns; the arrival has committed.
// PIN: TestHandleStoreBlockCompleted_AContainedPartAtAnInteriorDropIsHeld
func (e *Engine) stampContainmentArrival(binID int64, destNode *nodes.Node, payloadCode, site string) {
	if destNode == nil || payloadCode == "" || binID <= 0 {
		return
	}
	stamped, err := e.db.StampContainmentArrival(binID, destNode.ID, payloadCode, "containment-divert")
	if err != nil {
		e.logFn("engine: containment arrival stamp for bin %d at %s (%s): %v", binID, destNode.Name, site, err)
		return
	}
	if stamped {
		e.logFn("containment: bin %d arrived at %s (payload %s is contained, %s) - hold marker stamped",
			binID, destNode.Name, payloadCode, site)
		e.notifyContainmentChanged()
	}
}
