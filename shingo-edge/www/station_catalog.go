package www

import (
	"time"

	"shingo/protocol"
	"shingoedge/corecopy"
	"shingoedge/domain"
)

// catalogFeedClock is what the catalog stamp asks of the engine: the feed
// book's times for the catalog copy and whether Core speaks feeds. Asked by
// assertion, as the containment release asks holdMarker, so a handler test's stub
// engine stamps nothing.
type catalogFeedClock interface {
	FeedTimes(key string) (receivedAt, confirmedAt time.Time, restored bool)
	CoreSpeaksFeeds() bool
}

// stampStationCatalog sets view.Catalog from the held catalog copy's times:
// "as of" when corecopy.CurrentAt calls the copy old, the rule bins and
// containment apply; known false when Core speaks feeds and no copy
// is held at all, containment's rule. Memory only: no statement. The crossing
// of the threshold is announced by the copies themselves (corecopy.Copies.Age),
// since the board does not poll.
func stampStationCatalog(eng any, view *domain.OperatorStationView, now time.Time) {
	fc, ok := eng.(catalogFeedClock)
	if !ok {
		return
	}
	received, confirmed, restored := fc.FeedTimes(protocol.FeedCatalog)
	if received.IsZero() && confirmed.IsZero() {
		if fc.CoreSpeaksFeeds() {
			view.Catalog = &domain.CatalogKnown{Known: false}
		}
		return
	}
	current, old := corecopy.CurrentAt(received, confirmed, restored, now)
	if !old {
		return
	}
	at := current.UTC()
	view.Catalog = &domain.CatalogKnown{Known: true, AsOf: &at}
}
