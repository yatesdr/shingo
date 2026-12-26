package www

import (
	"time"

	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/service"
)

// stampStationBins stamps a station view's bins (StationService.StampBins) and
// each tile's press, and says whether the bins are known (view.bins). They come
// from the Edge's copy of Core's node-bins feed (LocalNodeBins) and nothing
// else: with nothing held, or before this process's first ack from Core, the
// bins are not known. While the doors would refuse on the copy (the decision rule,
// NodeBinsState.Why) they are waiting, which the sign says, never "Live". A
// copy unconfirmed past engine.FeedAsOfAfter is drawn all the same, with the
// time it was last current. The Production page reads the same copy and,
// with no "as of" to show, draws no bin from a copy CurrentAt calls old.
// PIN: TestStationView_BinsFromTheCopyOnly, TestStationView_TheBinsSignBeforeThisEdgesFirstAck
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
	}
	view.Bins = binsKnownOf(held, time.Now())
}

// binsKnownOf is the sign's reading of the held copy (NodeBinsState.Reading):
// known once held and this process acked, waiting while the doors would
// refuse on it.
func binsKnownOf(held engine.NodeBinsState, now time.Time) *domain.BinsKnown {
	known, waiting := held.Reading()
	return &domain.BinsKnown{Known: known, Waiting: waiting, AsOf: binsAsOf(held, now)}
}

// binsAsOf is when a held copy was last current, set only when that is longer
// ago than engine.FeedAsOfAfter (engine.CurrentAt, the screens' rule).
func binsAsOf(held engine.NodeBinsState, now time.Time) *time.Time {
	if !held.Held {
		return nil
	}
	current, old := engine.CurrentAt(held.ReceivedAt, held.ConfirmedAt, now)
	if !old {
		return nil
	}
	at := current.UTC()
	return &at
}
