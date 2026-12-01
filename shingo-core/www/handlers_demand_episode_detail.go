package www

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"shingo/protocol"
)

// handlers_demand_episode_detail.go is origin-indexed forensics:
// /demand-episodes/{originID} opens a single demand and shows every order it
// spawned, each linked to its mission detail (/missions/{orderID}), which holds
// the transitions, legs and logs. It is no cycle browser over takt: the
// production-cycle surfaces read bin_uop_ledger at the takt grain, while this
// reads the order/mission lifecycle at the demand grain.

// childOrderLimit caps how many child orders one episode's page lists: a query
// scope, not a display constant (config/provenance.go), said on the page in
// words when it bites, like episodeWindow and episodeLimit. The number is a
// guess, declared as one: children per episode are unmeasured at a plant (the
// simulator's mean of 3.36, max 13, is a property of demo.yaml's tick rates).
// 500 should never bite on anything like the sim, so a bite is itself the
// finding, reported to the page rather than applied silently.
const childOrderLimit = 500

func (h *Handlers) handleDemandEpisodeDetail(w http.ResponseWriter, r *http.Request) {
	originID := chi.URLParam(r, "originID")

	// Validated before it reaches Postgres: origin_id is a UUID column, so a
	// malformed segment makes the driver raise `invalid input syntax for type
	// uuid`, which this page would render as "the episode store could not be
	// read": a bad request shown as an outage. A typo in a URL is a 400.
	if _, err := uuid.Parse(originID); err != nil {
		http.Error(w, "invalid episode id", http.StatusBadRequest)
		return
	}

	now := time.Now()
	c := h.engine.AppConfig().DisplayConstants()

	data := map[string]any{
		"Page":         "demand-episodes",
		"WorryAfter":   FormatDuration(c.WorryAfter),
		"ConcernAfter": FormatDuration(c.ConcernAfter),
		"MinExpected":  c.MinExpectedOrders,
		"OriginID":     originID,
	}

	origin, err := h.engine.DemandEpisodeService().Get(originID)
	if err != nil {
		// A read failure, shown as itself. Rendering "no such episode" here would
		// tell someone their link was wrong when the truth is the database is
		// unreachable.
		data["LoadError"] = err.Error()
		h.render(w, r, "demand-episode.html", data)
		return
	}
	if origin == nil {
		// The OTHER fact, and it gets the other status code. nil-nil from the
		// service is "the query ran and this episode does not exist" — a 404, not
		// an error banner.
		http.Error(w, "episode not found", http.StatusNotFound)
		return
	}

	// The child read is allowed to fail ON ITS OWN and the page still renders.
	// The error is carried INTO the builder rather than handled here, because the
	// decision it drives — "unknown orders" instead of "no orders" — belongs
	// beside the count it replaces, where a test can reach it.
	children, truncated, childErr := h.engine.DemandEpisodeService().Orders(originID, childOrderLimit)

	detail := BuildEpisodeDetail(*origin, children, truncated, childErr, now, c)
	detail.ChildrenLimit = childOrderLimit
	if origin.Kind == protocol.EpisodeKindThreshold {
		detail.showInUoP(*origin, h.payloadRatios()[origin.PayloadCode])
	}

	data["Detail"] = detail
	h.render(w, r, "demand-episode.html", data)
}
