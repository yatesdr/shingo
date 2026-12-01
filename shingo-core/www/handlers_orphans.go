package www

import (
	"net/http"
	"time"
)

// handlers_orphans.go is the orphan lane and its trend. An orphan is an order
// that should have carried a demand origin and did not (origin_class =
// 'orphan'); a finding should stay as found, not deleted and not attached
// later: the bucket is the evidence a reconciliation gap existed. It is its own
// page, not a panel on /demand-episodes: an orphan is an order with no
// episode, so it has no row to sit on there.

// orphanWindow is how far back the trend reaches: a query scope stated on the
// page in words, like episodeWindow (the bucket width inside it does carry
// provenance: config.DisplayConfig). Seven days, not the browser's 24 hours,
// because this surface's value is a slope: a day of hourly buckets is 24
// points and a week 168, and the alarm is "the rate has been climbing", which
// a single day cannot show.
const orphanWindow = 7 * 24 * time.Hour

func (h *Handlers) handleOrphans(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	c := h.engine.AppConfig().DisplayConstants()
	since := now.Add(-orphanWindow)

	data := map[string]any{
		"Page":            "orphans",
		"WindowDays":      int(orphanWindow / (24 * time.Hour)),
		"BucketLabel":     FormatDuration(c.OrphanBucket),
		"MinBucketOrders": c.MinBucketOrders,
	}

	// ── The lane ─────────────────────────────────────────────────────────────
	sites, err := h.engine.DemandEpisodeService().OrphanSites()
	if err != nil {
		// SHOWN, NOT SWALLOWED. An empty lane is the single most reassuring
		// thing this page can say — "no orders lost their origin anywhere" —
		// and on the day the read breaks it is also the least true.
		data["LaneError"] = err.Error()
	} else {
		data["Lane"] = BuildOrphanLane(sites, now)
	}

	// ── The trend ────────────────────────────────────────────────────────────
	buckets, err := h.engine.DemandEpisodeService().OrphanTrend(since, c.OrphanBucket)
	if err != nil {
		// Same rule. A trend rendered from nothing is a flat line at zero, and
		// a flat line at zero is exactly what a healthy plant looks like.
		data["TrendError"] = err.Error()
	} else {
		data["Trend"] = BuildOrphanTrend(buckets, since, now, c)
	}

	h.render(w, r, "orphans.html", data)
}
