package engine

import (
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingocore/store"
	"shingocore/store/demands"
)

// threshold_episodes.go: the demand grain, Core side, for the threshold
// monitor (Core owns threshold and kanban episodes; cell and changeover
// episodes are authored on the Edge). A threshold episode is a continuous
// period during which a place's in-loop total sat below its threshold. The
// check is level-triggered, and minting on a level would make a demand per
// debounce window, so the open row turns it into an edge: its presence answers
// "already below". The state is the table: an open episode is read from
// demand_origins when needed (the partial unique index on episode_key), so it
// cannot disagree with the row. One grain: (core_node_name, payload).
// PIN: TestThresholdEpisode_OneEpisodeAcrossManyEvaluations

// openThresholdEpisode records the falling edge: it mints an episode for a place
// that has none open and returns its origin id, or "" after logging why it
// could not. The partial unique index arbitrates a race: the loser's write
// returns store.ErrEpisodeAlreadyOpen and it joins the winner's episode (not
// ON CONFLICT DO NOTHING, which would also swallow a real failure; the store's
// conflict arm only promotes a forecast, store.OpenCoreEpisode). Called with
// m.mu not held: holding it across the INSERT would serialise every evaluation.
// PIN: TestReadThrough_ConcurrentFallingEdgeOpensOne
func (m *ThresholdMonitor) openThresholdEpisode(key string, b thresholdEntry, total int) string {
	if m.eng == nil || m.eng.db == nil {
		return ""
	}
	expected, reason := m.expectedOrdersForThreshold(b, total)
	origin := store.DemandOrigin{
		OriginID:   uuid.NewString(),
		EpisodeKey: key,
		Kind:       protocol.EpisodeKindThreshold,
		// The binding that decided it, station included — the station is data
		// on the episode, not part of the place.
		TriggerRef:   "binding:" + b.stationID + "|" + b.coreNodeName + "|" + b.payloadCode,
		StationUID:   b.stationID,
		CoreNodeName: b.coreNodeName,
		PayloadCode:  b.payloadCode,
		// The record's clock, not the monitor's: demand_origins is stamped in
		// wall time by every writer and its readers measure against it, while
		// the monitor's intervals run on the process clock, which a sim runs
		// ahead. In production the two are the same.
		// PIN: TestThresholdEpisode_StampedInWallTime
		OpenedAt:              time.Now().UTC(),
		OpenedTotal:           total,
		Threshold:             b.threshold,
		ExpectedOrders:        expected,
		ExpectedUnknownReason: reason,
	}
	id, err := m.eng.db.OpenThresholdEpisode(origin)
	if errors.Is(err, store.ErrEpisodeAlreadyOpen) {
		winner, rerr := m.eng.db.OpenOriginForKey(key)
		if rerr == nil && winner != "" {
			m.eng.dbg("threshold_monitor: demand for %s opened concurrently; joining origin=%s", key, winner)
			return winner
		}
		m.eng.logFn("threshold_monitor: open demand episode key=%s: lost the mint race and could not read the winner (%v) — NOT FIRING, an order with no episode cannot be subtracted by the next ask", key, rerr)
		return ""
	}
	if err != nil {
		// A failure to record must never look like a recording: no origin, so
		// no fire, and the next evaluation tries again.
		m.eng.logFn("threshold_monitor: open demand episode key=%s: %v — NOT FIRING, an order with no episode cannot be subtracted by the next ask", key, err)
		return ""
	}
	// The row's id, not the one proposed: a forecast at the key is promoted in
	// place and keeps its own origin_id (store.OpenCoreEpisode).
	origin.OriginID = id
	m.eng.logFn("threshold_monitor: DEMAND OPENED origin=%s station=%s loader=%s payload=%s total=%d threshold=%d expected_orders=%s",
		origin.OriginID, b.stationID, b.coreNodeName, b.payloadCode, total, b.threshold,
		describeExpected(expected, reason))
	return origin.OriginID
}

// closeThresholdEpisode ends the open episode for a place, if there is one.
// One read and, only when a row is open, one write.
func (m *ThresholdMonitor) closeThresholdEpisode(key, reason, closedBy string) {
	if m.eng == nil || m.eng.db == nil {
		return
	}
	originID, err := m.eng.db.OpenOriginForKey(key)
	if err != nil {
		m.eng.logFn("threshold_monitor: read open demand for %s: %v (closing nothing)", key, err)
		return
	}
	if originID == "" {
		return
	}
	m.closeThresholdEpisodeByID(originID, key, reason, closedBy)
}

// closeThresholdEpisodeByID writes one close and reports whether a row moved.
//
// BY ORIGIN, NOT BY KEY. The close names the episode it read, so a caller
// holding a stale candidate — read before a concurrent close-and-reopen —
// cannot close the newer episode for the same place.
func (m *ThresholdMonitor) closeThresholdEpisodeByID(originID, key, reason, closedBy string) bool {
	closed, err := m.eng.db.CloseDemandOriginByID(originID, reason, closedBy, time.Now().UTC()) // the record's clock (openThresholdEpisode)
	if err != nil {
		// The row stays open, which is the truth: the next rising edge, or the
		// reconciling sweep, closes it.
		m.eng.logFn("threshold_monitor: close demand episode origin=%s key=%s: %v", originID, key, err)
		return false
	}
	if !closed {
		// Already closed by another path. Ordinary — several sites evaluate the
		// edges and the sweep runs underneath all of them — and specifically NOT
		// counted as the sweep's work, or closed_by's whole purpose (measuring
		// how much of the closing the notification paths have stopped doing)
		// would be inflated by races it did not win.
		return false
	}
	m.eng.logFn("threshold_monitor: DEMAND CLOSED origin=%s key=%s reason=%s by=%s", originID, key, reason, closedBy)
	return true
}

// closeThresholdEpisodesNotIn closes every candidate episode whose place has no
// live binding, and returns the keys it actually closed.
//
// The set difference itself lives in staleEpisodeKeys, shared with the
// keeper's config-withdrawn pass. Keys where the UPDATE moved no row are
// left out on purpose: another path had already closed that episode.
func (m *ThresholdMonitor) closeThresholdEpisodesNotIn(candidates map[string]string, live map[string]bool, closedBy string) []string {
	if m.eng == nil || m.eng.db == nil {
		return nil
	}
	var closed []string
	for _, key := range staleEpisodeKeys(candidates, live) {
		if m.closeThresholdEpisodeByID(candidates[key], key, protocol.CloseReasonThresholdRemoved, closedBy) {
			closed = append(closed, key)
		}
	}
	return closed
}

// reconcileThresholdBindings is the sweep's threshold pass: close every open
// threshold episode whose place no longer has a monitored binding. Close-only:
// it never evaluates a level or creates an order. The precondition is the
// binding, not the level: the rising edge owns the level close (`recovered`),
// and a second opinion would race it. What no notification path owns is a
// binding that vanished with nothing firing (a derive that reports no change,
// a row deleted by hand). Both inputs are the database, and a place with no
// binding is not evaluated, so nothing re-opens what it closes. Keyed by
// place: an episode stays open while any station's row still monitors it.
// PIN: TestThresholdEpisode_RemovedBindingClosesEvenWhenPayloadSurvives
// PIN: TestThresholdEpisode_SweepReadErrorIsNotAnEmptyBindingSet
func (m *ThresholdMonitor) reconcileThresholdBindings() int {
	if m.eng == nil || m.eng.db == nil {
		return 0
	}
	entries, err := m.eng.db.ListDemandThresholds()
	if err != nil {
		// A read failure is not an empty binding set: treated as one it would
		// close every open threshold episode on a transient Postgres blip,
		// looking exactly like a very effective sweep.
		m.eng.logFn("demand_reconciler: list demand thresholds: %v", err)
		return 0
	}
	live := make(map[string]bool, len(entries))
	for _, e := range entries {
		// A threshold of 0 is the opt-out. ListDemandThresholds already filters
		// it in SQL; it is checked here too because "live" is the set this sweep
		// closes against, and a widened query would keep opted-out episodes open.
		if e.ReplenishUOPThreshold <= 0 {
			continue
		}
		live[placeKey(e.CoreNodeName, e.PayloadCode)] = true
	}

	open, err := m.eng.db.ListOpenThresholdEpisodes()
	if err != nil {
		m.eng.logFn("demand_reconciler: list open threshold episodes: %v", err)
		return 0
	}
	candidates := make(map[string]string, len(open))
	for _, o := range open {
		candidates[placeKey(o.CoreNodeName, o.PayloadCode)] = o.OriginID
	}
	return len(m.closeThresholdEpisodesNotIn(candidates, live, protocol.ClosedBySweep))
}

// closeThresholdEpisodesForChangedBindings ends the episodes whose binding was
// edited: the denominator moved, or the binding went. The next evaluation
// opens a new one; carrying the old across the change would divide its
// cost_ratio by a threshold not in force for most of its life. A new
// threshold of zero (a vanished binding arrives as one, and zero is the
// opt-out) is not a new denominator: the place is no longer watched, so the
// close is `threshold_removed`, as the sweep's. A newly added binding has no
// open episode, so this is a no-op for it.
// PIN: TestThresholdEpisode_ThresholdChangeClosesAndReopens
func (m *ThresholdMonitor) closeThresholdEpisodesForChangedBindings(changes []demands.RegistryChange) {
	for _, c := range changes {
		if c.OldThreshold == c.NewThreshold {
			continue
		}
		reason := protocol.CloseReasonThresholdChanged
		if c.NewThreshold <= 0 {
			reason = protocol.CloseReasonThresholdRemoved
		}
		m.closeThresholdEpisode(placeKey(c.CoreNodeName, c.PayloadCode), reason, protocol.ClosedByNotification)
	}
}

// expectedOrdersForThreshold is the system's stated intent at the falling edge:
// ceil((threshold - opened_total) / capacity). opened_total is clamped at 0, or
// a negative reading makes a count from garbage. NULL, not 0 or 1, when the
// capacity is unknowable: both would render as a real ratio, and the surface
// shows a dash.
// PIN: TestThresholdEpisode_NegativeTotalClampsTheDenominator
// PIN: TestThresholdEpisode_UnknowableDenominatorIsNull
func (m *ThresholdMonitor) expectedOrdersForThreshold(b thresholdEntry, total int) (*int, string) {
	p, err := m.eng.db.GetPayloadByCode(b.payloadCode)
	if err != nil {
		return nil, "capacity lookup failed"
	}
	if p == nil {
		return nil, "payload not in catalog"
	}
	if p.UOPCapacity <= 0 {
		return nil, "payload has no uop_capacity"
	}
	opened := total
	if opened < 0 {
		opened = 0
	}
	gap := b.threshold - opened
	if gap <= 0 {
		// Below threshold but the gap rounds to nothing — one bin closes it.
		one := 1
		return &one, ""
	}
	n := (gap + p.UOPCapacity - 1) / p.UOPCapacity
	return &n, ""
}

// describeExpected renders expected_orders for a log line without lying about
// a NULL. "unknown (reason)" is not the same statement as "0".
func describeExpected(expected *int, reason string) string {
	if expected == nil {
		if reason == "" {
			reason = "unknown"
		}
		return "unknown (" + reason + ")"
	}
	return strconv.Itoa(*expected)
}
