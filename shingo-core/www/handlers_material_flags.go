package www

import (
	"net/http"
	"time"
)

// The material-flags page: what someone should go and look at now. It is not
// "material downtime": ShinGo records that a place asked for material and when
// the asking stopped, not whether a line stopped or anyone waited, and a deep
// negative ledger is a cycle count. Its sections each have their own heading,
// selector and owner, on one page because they look alike on a bad day and go
// to different people. It is apart from /demand-episodes because half its rows
// are carriers, not episodes.

// materialFlagLimit caps the episode read.
//
// NOT A DISPLAY CONSTANT in the provenance sense — it is a query cap, the same
// class as episodeLimit and stated on the page in words when it bites. The
// constants that carry provenance are the ones a reader could mistake for
// knowledge about the floor.
const materialFlagLimit = 200

func (h *Handlers) handleMaterialFlags(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	c := h.engine.AppConfig().DisplayConstants()

	data := map[string]any{
		"Page":              "material-flags",
		"WorryAfter":        FormatDuration(c.WorryAfter),
		"ConcernAfter":      FormatDuration(c.ConcernAfter),
		"StaleBindingAfter": FormatDuration(c.StaleBindingAfter),
		"OverpackBinloads":  FormatRatio(c.OverpackBinloads),
	}

	// The display constants are validated here, reported on the page rather
	// than refused at startup: a display constant must not stop Core booting,
	// and an inverted worry_after / concern_after would leave the bands
	// unreachable and the page wrong and quiet. The page renders with the
	// resolved values and says they are inconsistent.
	if err := c.Validate(); err != nil {
		data["ConfigError"] = err.Error()
	}

	// The episode half. since = now: List's scope is "open, plus anything
	// that closed inside the window", so the present instant returns every open
	// episode and no closed ones. A closed episode is history, not a flag.
	episodes, truncated, err := h.engine.DemandEpisodeService().List(now, materialFlagLimit)
	if err != nil {
		// SHOWN, NOT SWALLOWED. An empty flag list is the most reassuring thing
		// this page can say and, on the day the read breaks, the least true. Same
		// family as rendering absence as zero, and worse here: this page exists to
		// be believed when it is quiet.
		data["FlagError"] = err.Error()
	} else {
		rows := make([]EpisodeRow, 0, len(episodes))
		for _, e := range episodes {
			rows = append(rows, BuildEpisodeRow(e, now, c))
		}
		flags, summary := SelectMaterialFlags(rows)
		data["Flags"] = flags
		data["FlagSummary"] = summary
		data["FlagsTruncated"] = truncated
		data["FlagLimit"] = materialFlagLimit
	}

	// The ledger half: a second read, whose failure is not the page's. One
	// half being unreadable must not make the other look absent, and an empty
	// candidate table must not render as though the carriers had been read.
	carriers, err := h.engine.CarrierBindings()
	if err != nil {
		data["BindingError"] = err.Error()
	} else {
		rows, summary := BuildBindingRows(carriers, now, c)
		showLedgersInUoP(rows, h.payloadRatios())
		data["Bindings"] = rows
		data["BindingSummary"] = summary

		// The carrier-rule half: the same read, a second selector ("which
		// carrier can never be fetched", beside "whose count has had longest to
		// drift"), so the page cannot contradict itself about how many carriers
		// exist. It shares BindingError: one read, one way to fail.
		undeclared, undeclaredSummary := SelectUndeclaredCarriers(carriers, now)
		data["Undeclared"] = undeclared
		data["UndeclaredSummary"] = undeclaredSummary
	}

	h.render(w, r, "material-flags.html", data)
}
