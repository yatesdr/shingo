package www

import (
	"time"

	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/service"
)

// stampStationBins stamps a station view's bins (StationService.StampBins) and
// each tile's press, and says whether the bins are known (view.bins). They come
// from the Edge's copy of Core's node-bins feed (LocalNodeBins), a restart's
// included, and nothing else: with nothing held the bins are not known. While
// the doors would refuse on the copy (the decision rule, NodeBinsState.Why)
// they are waiting, which the sign says, never "Live". A copy
// corecopy.CurrentAt calls old is drawn all the same, with the time it was last
// current. The Production page reads the same copy and, with no "as of" to
// show, draws no bin from an old one.
// PIN: TestStationView_BinsFromTheCopyOnly, TestStationView_TheBinsSignBeforeThisEdgesFirstAck
// PIN: TestStationView_ABinWhoseLoadWaitsOwesNoTrip
func stampStationBins(eng ServiceAccess, view *domain.OperatorStationView) {
	held := eng.LocalNodeBins()
	var rows map[string]service.BoardBin
	if held.Held {
		rows = service.BoardBinsFromCopy(held.Rows)
	}
	eng.StationService().StampBins(view, rows, held.Held, held.Groups)
	for i := range view.Nodes {
		at := view.Nodes[i].Node.CoreNodeName
		view.Nodes[i].Press, view.Nodes[i].RequestPress = held.Presses[at], held.RequestsAt(at)
		if l := view.Nodes[i].Loader; l != nil && held.Loading[at] {
			l.TripOwed = false // Core sends the bin on as it answers the LOAD
		}
	}
	view.Bins = binsKnownOf(held, time.Now())
}

// binsKnownOf is the sign's reading of the held copy (NodeBinsState.Reading):
// known once held, waiting while the doors would refuse on it.
func binsKnownOf(held engine.NodeBinsState, now time.Time) *domain.BinsKnown {
	known, waiting := held.Reading()
	return &domain.BinsKnown{Known: known, Waiting: waiting, AsOf: binsAsOf(held, now)}
}

// binsAsOf is when a held copy was last current, set only when it is old
// (corecopy.CurrentAt, the screens' rule).
func binsAsOf(held engine.NodeBinsState, now time.Time) *time.Time {
	if !held.Held {
		return nil
	}
	current, old := corecopy.CurrentAt(held.ReceivedAt, held.ConfirmedAt, held.Restored, now)
	if !old {
		return nil
	}
	at := current.UTC()
	return &at
}
