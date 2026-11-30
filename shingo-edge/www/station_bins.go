package www

import (
	"time"

	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/service"
)

// stampStationBins stamps a station view's bins (StationService.StampBins)
// and says whether they are known (view.bins). They come from the Edge's
// copy of Core's node-bins feed (LocalNodeBins) and nothing else: with
// nothing held (before the first snapshot, or a Core without the feed) the
// bins are not known. A copy unconfirmed past engine.FeedAsOfAfter is drawn
// all the same, with the time it was last current. The Production page reads
// the same copy by the same rule (enrichViewBinState) and, with no "as of" to
// show, draws no bin from a copy the rule calls old.
// PIN: TestStationView_BinsFromTheCopyOnly
func stampStationBins(eng ServiceAccess, view *domain.OperatorStationView) {
	held := eng.LocalNodeBins()
	var rows map[string]service.BoardBin
	if held.Held {
		rows = service.BoardBinsFromCopy(held.Rows)
	}
	eng.StationService().StampBins(view, rows, held.Held, held.Groups)
	view.Bins = &domain.BinsKnown{Known: held.Held, AsOf: binsAsOf(held, time.Now())}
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
