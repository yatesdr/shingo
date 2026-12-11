package engine

import (
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/config"
	"shingocore/messaging"
	"shingocore/store"
)

// demand_reconciler.go: the correctness floor under Core's close paths. Every
// site that closes a demand episode is a notification path, and some changes
// notify nobody: demands.SyncDerivedRegistry reports only the rows whose
// threshold value moved, so a binding that vanishes and returns unchanged emits
// no RegistryChange, and a row deleted by hand announces itself to nobody. So
// this sweep closes any open episode whose precondition no longer holds,
// however it stopped holding; the notification sites close promptly, this
// closes eventually. It is the Core half: Core owns the threshold bindings and
// the ownerless cases (orphan aging, childless auto-close); the Edge sweeps
// cell and changeover episodes, whose state it holds.
// PIN: TestDemandReconciler_ClosesWhatNoNotificationPathEverSees
// PIN: TestDemandReconciler_LeavesAnEpisodeWhosePreconditionHolds

// startDemandReconciler launches the sweep loop. A non-positive interval
// disables it: that is the pre-sweep behaviour, deliberately reachable so a
// plant can take the floor away while bisecting a problem without a rebuild.
func (e *Engine) startDemandReconciler() {
	if e.demandReconcileInterval() <= 0 {
		e.logFn("demand_reconciler: DISABLED (demand.reconcile_interval <= 0) — episodes close only via the notification paths")
		return
	}
	e.loops.spawn(e.runDemandReconciler)
}

// runDemandReconciler runs reconcileDemandEpisodes every demand reconcile
// interval until the engine stops.
func (e *Engine) runDemandReconciler() {
	ticker := clock.Default().NewTicker(e.demandReconcileInterval())
	defer ticker.Stop()
	for {
		select {
		case <-e.stopChan:
			return
		case <-ticker.C():
			e.reconcileDemandEpisodes()
		}
	}
}

func (e *Engine) demandReconcileInterval() time.Duration {
	if e.cfg == nil {
		return 0
	}
	return e.cfg.Demand.ReconcileInterval
}

// reconcileDemandEpisodes is one pass, split from the loop so tests drive it.
// Every pass counts what it did and logs a non-zero count, so "closed nothing
// this month" is a readable fact. The binding pass runs first; the childless
// pass leaves threshold episodes alone, so only the binding pass closes them
// as threshold_removed.
func (e *Engine) reconcileDemandEpisodes() {
	byBinding := 0
	if e.thresholdMonitor != nil {
		byBinding = e.thresholdMonitor.reconcileThresholdBindings()
	}
	childless, unreachable := e.reconcileChildlessEpisodes()
	orphans := e.reconcileOrphanOrders()

	if byBinding == 0 && childless == 0 && orphans == 0 {
		// Nothing to say, every minute, forever. The counts still exist — the
		// per-item lines above carry them when they are non-zero — and burning
		// a plant's journal on "did nothing" is how the lines that matter stop
		// being read.
		e.dbg("demand_reconciler: pass clean (%d open episode(s) on an unreachable Edge)", unreachable)
		return
	}
	e.logFn("demand_reconciler: closed %d threshold episode(s) whose binding is gone, %d childless episode(s) as %s, aged out %d orphan order(s); %d open episode(s) left alone on an unreachable Edge",
		byBinding, childless, protocol.CloseReasonUnattributed, orphans, unreachable)
}

// reconcileChildlessEpisodes closes open episodes that have never produced a
// single order, and reports how many it left alone because their Edge is
// unreachable. A new Core against an older Edge gets orders with no origin,
// so every episode it opens has zero children, and a long-open episode is the
// loudest row on the demand surface. Zero children is evidence only if Core
// could have received children: an episode whose Edge Core has not heard from
// inside the horizon (classifyEdgeContact, a positive assertion on a
// timestamp) is logged as an honest unknown, not closed. The unknown is
// derived from edge_registry.last_heartbeat at read time, not stored.
// PIN: TestDemandReconciler_ChildlessOnAnUnreachableEdgeIsNotAFinding
func (e *Engine) reconcileChildlessEpisodes() (closed int, unreachable int) {
	states, err := e.db.ListOpenEpisodeStates()
	if err != nil {
		// Not evidence that anything is stale. Leaving every episode open is
		// the honest outcome; the next pass asks again.
		e.logFn("demand_reconciler: list open episodes: %v", err)
		return 0, 0
	}
	grace := e.cfg.Demand.ChildlessGrace
	if grace <= 0 {
		// A zero grace would close every episode the instant it opened, before
		// its first order could possibly have been created — so an unset value
		// must not be read as "no waiting required".
		grace = 15 * time.Minute
	}
	now := time.Now().UTC()
	cutoff := now.Add(-grace)
	horizon := e.edgeSilenceHorizon()

	for i := range states {
		s := &states[i]
		if s.Kind == protocol.EpisodeKindKanban || s.Kind == protocol.EpisodeKindThreshold {
			// Exempt: zero children is evidence only for demand whose orders
			// arrive from an Edge. Core creates a kanban episode's asks and a
			// threshold episode's orders itself, origin stamped, so none means
			// none were wanted; the keeper (closeWithdrawn) and the monitor's own
			// edges end these.
			// PIN: TestDemandReconciler_LeavesThresholdEpisodesToTheMonitor
			// PIN: TestDemandReconciler_LeavesKanbanEpisodesToTheKeeper
			continue
		}
		contact := classifyEdgeContact(s.EdgeLastSeen, now, horizon)
		if contact != edgeContactRecent {
			unreachable++
			e.dbg("demand_reconciler: episode %s (%s, station=%s) left open — %s",
				s.OriginID, s.Kind, s.StationUID, describeEdgeSilence(s, contact, horizon))
			continue
		}
		if s.Children > 0 {
			continue
		}
		if !s.OpenedAt.Before(cutoff) {
			continue
		}
		// Unattributed, not recovered or cancelled: no order was attributed to
		// the demand, and the word keeps saying so. Inferred, so it does not bump
		// the revision: a provisional close over an episode Core does not own,
		// which the owner's real close replaces (CloseDemandOriginInferred).
		// PIN: TestDemandReconciler_InferredCloseStepsAsideForTheRealOne
		ok, err := e.db.CloseDemandOriginInferred(s.OriginID, protocol.CloseReasonUnattributed,
			protocol.ClosedBySweep, now)
		if err != nil {
			e.logFn("demand_reconciler: close childless episode %s: %v", s.OriginID, err)
			continue
		}
		if !ok {
			continue
		}
		closed++
		e.logFn("demand_reconciler: CLOSED %s origin=%s key=%s kind=%s — open %s with zero orders against it",
			protocol.CloseReasonUnattributed, s.OriginID, s.EpisodeKey, s.Kind,
			now.Sub(s.OpenedAt).Round(time.Second))
	}
	return closed, unreachable
}

// edgeContact is what Core can POSITIVELY assert about hearing from a station.
//
// It is a tri-state rather than a bool because two of the three values are
// different kinds of "we do not know", and an operator has to be able to tell
// them apart — but only ONE value licenses a close, so the two unknowns behave
// identically to the sweep and differ only in what they say.
type edgeContact int

const (
	// edgeContactNever — Core holds no heartbeat timestamp for this station at
	// all: no registry row, or a row that registered and then went quiet before
	// its first heartbeat. Core has never heard a word from it, so it cannot
	// have missed hearing one either.
	edgeContactNever edgeContact = iota
	// edgeContactSilent — Core has a timestamp and it is older than the
	// horizon. The station was up and is not now.
	edgeContactSilent
	// edgeContactRecent: Core heard from this station inside the horizon. It is
	// the value that licenses closing an episode on a zero child count: under it
	// a child would have reached Core had one been created.
	edgeContactRecent
)

// classifyEdgeContact answers "when did Core last hear from this Edge" and
// grades the answer; no timestamp is an unknown, not a no. It does not read
// `edge_registry.status != 'stale'`: that flag leaves 'active' only when
// MarkStaleEdges runs (CoreHandler.SweepStaleEdges), so reading it would take
// a staleness tracker that never ran for a healthy plant and close every open
// episode against a signal never computed.
// PIN: TestDemandReconciler_ReachabilityIsAPositiveAssertionNotAnAbsentFlag
func classifyEdgeContact(lastSeen *time.Time, now time.Time, horizon time.Duration) edgeContact {
	if lastSeen == nil {
		return edgeContactNever
	}
	if now.Sub(lastSeen.UTC()) > horizon {
		return edgeContactSilent
	}
	return edgeContactRecent
}

// edgeSilenceHorizon is how long a station may be quiet before Core stops
// treating the absence of its orders as evidence. It is the stale-edge pass's
// number, from the same config key: two knobs would let one declare a station
// gone while the other still treats its silence as ordinary.
func (e *Engine) edgeSilenceHorizon() time.Duration {
	if e.cfg == nil || e.cfg.Messaging.StaleEdgeThreshold <= 0 {
		return messaging.DefaultStaleEdgeThreshold
	}
	return e.cfg.Messaging.StaleEdgeThreshold
}

// describeEdgeSilence renders the honest unknown for an episode Core cannot
// judge, naming WHICH unknown it is.
//
// "Never heard from" and "stopped answering at 09:14" are different facts — one
// is a station that has never been up since Core booted, the other is a station
// that went away mid-episode — and collapsing them into "edge unreachable"
// throws away the half of the message that tells an operator where to look.
func describeEdgeSilence(s *store.OpenEpisodeState, c edgeContact, horizon time.Duration) string {
	if c == edgeContactNever || s.EdgeLastSeen == nil {
		return "Core has never heard from its Edge (" + s.StationUID +
			"), so a zero order count proves nothing"
	}
	return "Core has not heard from its Edge (" + s.StationUID + ") since " +
		s.EdgeLastSeen.UTC().Format(time.RFC3339) + ", over " + horizon.String() +
		" ago, so a zero order count proves nothing"
}

// reconcileOrphanOrders retires orphan findings older than the grace period.
// An orphan is an order that should have carried an origin and did not, the
// one origin_class that is a finding; with no deferred attach the set only
// grows, and an alarm that never clears reads as a broken one. Retiring stamps
// orphan_aged_at and keeps origin_class `orphan`: an aged orphan is still a
// finding, in another lane. It lives in this sweep because it is the same act,
// ending what has stopped being live, on one cadence.
// PIN: TestDemandReconciler_AgesOutOldOrphansOnly
func (e *Engine) reconcileOrphanOrders() int {
	grace := e.cfg.Demand.OrphanGrace
	if grace <= 0 {
		grace = config.DefaultDemandOrphanGrace
	}
	now := time.Now().UTC()
	n, err := e.db.AgeOutOrphanOrders(now.Add(-grace), now)
	if err != nil {
		e.logFn("demand_reconciler: age out orphan orders: %v", err)
		return 0
	}
	if n > 0 {
		e.logFn("demand_reconciler: aged out %d orphan order(s) older than %s — they stay recorded as orphans, they just stop being asked about",
			n, grace)
	}
	return int(n)
}
