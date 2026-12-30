package engine

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/config"
	"shingocore/service"
	"shingocore/store/messaging"
	"shingocore/store/orders"
	"shingocore/store/reconciliation"
	"shingocore/store/recovery"
)

// ReconciliationService runs the periodic reconciliation loop and the
// auto-confirm of stuck delivered orders. db is the ReconciliationStore
// interface (reconciliation_store.go), which *store.DB satisfies. The
// callbacks are late-bound by the engine once the dispatcher exists:
// confirmDelivered, called once per stuck order, routes through
// dispatch.LifecycleService.ConfirmReceipt so (Delivered → Confirmed) fires
// fireCompleted and EmitOrderCompleted, and the Edge leaves delivered.
type ReconciliationService struct {
	db    ReconciliationStore
	logFn LogFunc
	// bootAsks is each ask a crash left open on a live row, named at boot
	// (TakeBootAsks): order id to the asked vendor order id. Read by the
	// anomaly list and the pass; guarded by bootMu.
	bootMu           sync.Mutex
	bootAsks         map[int64]string
	confirmDelivered func(order *orders.Order) error
	// advanceCompound re-drives a compound (reshuffle) parent whose children
	// are all terminal. Late-bound to dispatch.Dispatcher.AdvanceCompoundOrder
	// in engine.New. The liveness backstop for reshuffle parents stranded in
	// `reshuffling` when a child→parent terminal event was missed (crash) or
	// never fired (the cancelled-child vector has no child→parent event arm).
	advanceCompound func(parentID int64) error
	// burialTally reads the burial shadow instrument's since-boot counts
	// (service/burial_shadow.go). Late-bound like the callbacks above, and for
	// the same wiring reason: BinService is constructed after this service.
	//
	// It rides THIS loop rather than getting a timer of its own because the
	// numbers are a soak reading, not an alert — one periodic line beside the
	// other tallies is exactly the cadence a week of data wants, and a second
	// loop would be a second thing to reason about for a measurement that is
	// meant to be deleted once it has answered.
	burialTally func() service.BurialTally
	// strandedBinSweep re-runs the A/B/C drop-point inference over every bin
	// left at _TRANSIT with no claim, and re-checks every bin riding a robot's
	// deck. Late-bound in engine.New like the callbacks above. It is the
	// guarantee and the terminal-event hook the fast path: a hook fires once
	// and can be missed (a crash between the terminalize and the event, a
	// cancel Core never saw as an event), and this asks the world instead.
	strandedBinSweep func()
	// lastFolderShadow is the previous folder-recognition reading, so the sweep
	// only speaks when the number has MOVED. See logFolderShadow.
	lastFolderShadow string
}

func newReconciliationService(db ReconciliationStore, logFn LogFunc) *ReconciliationService {
	return &ReconciliationService{db: db, logFn: logFn}
}

// Summary is the store's rollup with the asks named at boot counted in: each is
// an anomaly, and the plant is not ok while one is open.
func (s *ReconciliationService) Summary() (*reconciliation.Summary, error) {
	summary, err := s.db.GetReconciliationSummary()
	if err != nil {
		return nil, err
	}
	asks, err := s.bootAskAnomalies()
	if err != nil {
		return nil, err
	}
	if len(asks) > 0 {
		summary.TotalAnomalies += len(asks)
		if summary.Status == "ok" {
			summary.Status = "degraded"
		}
	}
	return summary, nil
}

// ListAnomalies is the store's findings and the asks named at boot that are
// still open (reconciliation_boot_asks.go).
func (s *ReconciliationService) ListAnomalies() ([]*reconciliation.Anomaly, error) {
	out, err := s.db.ListReconciliationAnomalies()
	if err != nil {
		return nil, err
	}
	asks, err := s.bootAskAnomalies()
	if err != nil {
		return nil, err
	}
	return append(out, asks...), nil
}

func (s *ReconciliationService) ListRecoveryActions(limit int) ([]*recovery.Action, error) {
	return s.db.ListRecoveryActions(limit)
}

// OrderHandMoves is the moves of an order's bins by a person driving a robot
// (service.HandMoveAction), newest first.
func (s *ReconciliationService) OrderHandMoves(orderID int64) ([]*recovery.Action, error) {
	return s.db.ListOrderRecoveryActions(service.HandMoveAction, orderID)
}

func (s *ReconciliationService) RequeueOutbox(id int64) error {
	return s.db.RequeueOutbox(id)
}

func (s *ReconciliationService) ListDeadLetterOutbox(limit int) ([]*messaging.OutboxMessage, error) {
	return s.db.ListDeadLetterOutbox(limit)
}

// Loop runs the reconciliation passes every interval until stopCh closes: the
// summary (logged when not ok), auto-confirm of stuck delivered orders (when
// its timeout is set), the stuck reshuffle-parent re-drive, the orphaned-reservation reap, the stranded-bin
// sweep and the shadow logs.
func (s *ReconciliationService) Loop(stopCh <-chan struct{}, interval, autoConfirmTimeout time.Duration) {
	if interval <= 0 {
		// Its one caller passes cfg.Staging.SweepInterval (engine_lifecycle.go).
		interval = config.DefaultStagingSweepInterval
	}
	// clock.Default(), not time.NewTicker: the cutoff below compares against
	// clock.Now(), and a loop on the wall clock would fire auto-confirm at 1x
	// against sim-time deadlines.
	ticker := clock.Default().NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C():
			summary, err := s.Summary()
			if err != nil {
				s.logFn("engine: reconciliation summary error: %v", err)
				continue
			}
			if summary.Status != "ok" {
				// expired_staged_bins, not `staged`: it counts bins whose staging
				// expired (the staged_bin_expired anomaly), not orders in status
				// `staged`, which sit under `stuck`. A short label once read a staging
				// deadlock (eight staged orders) as "staged=0".
				s.logFn("engine: reconciliation status=%s anomalies=%d stuck=%d expired_staged_bins=%d stale_edges=%d outbox=%d dead_letters=%d",
					summary.Status,
					summary.TotalAnomalies,
					summary.StuckOrders,
					summary.ExpiredStagedBins,
					summary.StaleEdges,
					summary.OutboxPending,
					summary.DeadLetters,
				)
			}
			if autoConfirmTimeout > 0 {
				if n, err := s.AutoConfirmStuckDeliveredOrders(autoConfirmTimeout); err != nil {
					s.logFn("engine: auto-confirm delivered error: %v", err)
				} else if n > 0 {
					s.logFn("engine: auto-confirmed %d stuck delivered orders", n)
				}
			}
			s.chaseEndedBootAsks()
			if n, err := s.AdvanceStuckReshuffleParents(); err != nil {
				s.logFn("engine: advance stuck reshuffle parents error: %v", err)
			} else if n > 0 {
				s.logFn("engine: re-drove %d stuck reshuffle parents", n)
			}
			if n, err := s.db.ReapOrphanedReservations(); err != nil {
				s.logFn("engine: reap orphaned reservations error: %v", err)
			} else if n > 0 {
				s.logFn("engine: reaped %d orphaned reservations from terminal/gone orders", n)
			}
			if s.strandedBinSweep != nil {
				s.strandedBinSweep()
			}
			s.logBurialShadow()
			s.logFolderShadow()
			s.logArrivalRefusals()
		}
	}
}

// logBurialShadow reports the burial instrument: two kinds of thing on one
// line. The soft count is data (placements that buried a plan, which the
// held-bin path turns into digs) and is silent at zero. The bypass count is a
// should-be-zero: the burial guard refuses a placement in front of a hard
// claim at the store-slot selector, so a non-zero bypass means a placement
// path reached a lane without consulting it, logged loudly even when the soft
// count is zero.
func (s *ReconciliationService) logBurialShadow() {
	if s.burialTally == nil {
		return // not wired (tests, or a build without BinService)
	}
	t := s.burialTally()
	if t.Bypass > 0 {
		head, tail, _ := strings.Cut(service.BurialBypassMarker, " ")
		s.logFn("burial-shadow BYPASS=%d (expected 0) — placements buried a hard claim that ALREADY "+
			"EXISTED when the placing order was committed, so the store-slot selector was never "+
			"asked. Find the placement path and route it through nodes.FindStoreSlotInLaneExcluding. "+
			"THIS COUNT is the number, not a grep of it; for the per-event lines search the journal "+
			"for %q followed by %q — split here so this line stays out of its own results.",
			t.Bypass, head, tail)
	}
	// Non-zero and not a defect, so reported apart, with no expected-zero
	// sentence: there is nothing to find, the claim did not exist yet. A
	// should-be-zero that is never zero for reasons nobody can act on stops
	// being read.
	if t.Churn > 0 {
		s.logFn("burial-shadow CHURN=%d — approved-then-invalidated: the buried claim arrived AFTER "+
			"the placing order was committed and driving, so no check at any Core moment could have "+
			"seen it. Accepted and healed — the cascade dissolves and re-plans. This is the measured "+
			"price of law 6 (~2.5 min of re-work per occurrence), not a defect, and non-zero is "+
			"expected on a busy plant.", t.Churn)
	}
	if t.BypassUndated > 0 {
		s.logFn("burial-shadow BYPASS-UNDATED=%d of BYPASS=%d — the placer had no moment to compare: no "+
			"selector stamp and no commit-to-fleet row. Counted as bypasses, the loud direction; these "+
			"are a missing date, not a found bypass.", t.BypassUndated, t.Bypass)
	}
	if t.DigPastGrant > 0 {
		s.logFn("burial-shadow DIGPASTGRANT=%d (expected 0) — a dig was admitted past a granted mouth: "+
			"its leg's bin was buried by a placer whose slot in that lane was bound before the dig was "+
			"born. The dig's planner should have waited (plan.DigFits' granted-mouth arm).", t.DigPastGrant)
	}
	if t.Soft == 0 && t.DigUncovered == 0 {
		return
	}
	s.logFn("burial-shadow tally (since boot): soft-hold burials %d (longest held at burial %s), "+
		"dig-uncovered %d",
		t.Soft, t.SoftLongestHeld.Round(time.Second), t.DigUncovered)
}

// logFolderShadow reports the folder-recognition window, which is what arms it:
// the tally is an in-process map, and FolderShadowReport, FolderShadowTally and
// FolderShadowSampled have no other reader. It speaks when the reading moves,
// so the last such line in the journal is the current reading; and at zero
// samples, once, since some sites have unverified reachability and "no site
// sampled" is a finding that tells a running instrument from a dead one.
func (s *ReconciliationService) logFolderShadow() {
	line := service.FolderShadowLine()
	if line == s.lastFolderShadow {
		return
	}
	s.lastFolderShadow = line

	total := 0
	for _, n := range service.FolderShadowTally() {
		total += n
	}
	if total == 0 {
		s.logFn("folder-shadow window (coordinator/ordinary/sampled per site): %s — no false positive "+
			"yet. Zero here does NOT clear a site: read the sampled count beside it, because a site "+
			"nothing reached and a site that never fired wrongly produce the same zero.", line)
		return
	}
	head, tail, _ := strings.Cut(service.FolderShadowMarker, " ")
	s.logFn("folder-shadow FALSE POSITIVES=%d (coordinator/ordinary/sampled per site): %s — these "+
		"firings landed on orders that own legs, whose NULL bin_id is permanent and correct. THIS "+
		"COUNT is the number the cutover quotes, not a grep of it; for the per-event lines search the "+
		"journal for %q followed by %q. The ordinary column is what the cutover must KEEP.",
		total, line, head, tail)
}

// logArrivalRefusals reports the arrival claim guard, beside logBurialShadow
// because it is the same kind of thing: a should-be-zero. A refusal means an
// order reached its destination carrying a bin the ledger says it does not own;
// both known causes (the swap-rebind clobber, the ghost eviction that wiped a
// live claim) are fixed, so a non-zero count is a third cause or a regression.
// Silent at zero. A refused delivery fails its order (arrival_guard.go).
func (s *ReconciliationService) logArrivalRefusals() {
	tally := ArrivalRefusalTally()
	total := 0
	for _, n := range tally {
		total += n
	}
	if total == 0 {
		return
	}
	head, tail, _ := strings.Cut(ArrivalRefusalMarker, " ")
	s.logFn("arrival-guard REFUSALS=%d (expected 0) — orders arrived carrying a bin the ledger says "+
		"they do not own; by site %v. THIS COUNT is the number, not a grep of it; for the per-event "+
		"lines search the journal for %q followed by %q — split here so this line stays out of its "+
		"own results.",
		total, tally, head, tail)
}

// AutoConfirmStuckDeliveredOrders confirms delivered orders that have been
// waiting longer than the configured timeout. Returns count of auto-confirmed orders.
func (s *ReconciliationService) AutoConfirmStuckDeliveredOrders(timeout time.Duration) (int, error) {
	if timeout <= 0 {
		return 0, nil
	}

	// Compare against the injectable clock, NOT the DB's wall NOW(): order
	// updated_at is stamped with clock.Now() (sim-time in sim — orders/orders.go),
	// so a wall-NOW() comparison never fires once the sim clock outruns wall time
	// (10× → immediately), silently stranding every delivery at 'delivered'. In
	// production clock.Now() == time.Now(), so behaviour is unchanged there.
	cutoff := clock.Now().UTC().Add(-timeout)
	rows, err := s.db.Query(`
		SELECT id
		FROM orders
		WHERE status = 'delivered'
		  AND completed_at IS NULL
		  AND updated_at < $1
		  AND NOT skip_auto_confirm
		ORDER BY updated_at ASC
		LIMIT 100`, cutoff)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var orderIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		orderIDs = append(orderIDs, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	if s.confirmDelivered == nil {
		// Unwired callback — never the production path (engine.New sets it),
		// but bare unit fixtures may construct the service without one.
		// Log + no-op rather than panic so the periodic Loop survives.
		s.logFn("engine: auto-confirm skipped (%d candidate orders): confirmDelivered callback not wired", len(orderIDs))
		return 0, nil
	}

	confirmed := 0
	for _, id := range orderIDs {
		order, err := s.db.GetOrder(id)
		if err != nil {
			s.logFn("engine: auto-confirm reload order %d: %v (skipping this pass; periodic loop retries)", id, err)
			continue
		}
		if order.Status != "delivered" {
			continue // no longer delivered — nothing to confirm
		}
		if err := s.confirmDelivered(order); err != nil {
			s.logFn("engine: auto-confirm order %d: %v", order.ID, err)
			continue
		}
		s.logFn("engine: auto-confirmed stuck delivered order %d (uuid=%s)", order.ID, order.EdgeUUID)
		s.db.RecordRecoveryAction("auto_confirm_delivered", "order", order.ID,
			fmt.Sprintf("auto-confirmed delivered order after %s timeout", timeout), "system")
		confirmed++
	}

	return confirmed, nil
}

// AdvanceStuckReshuffleParents is the liveness backstop for compound
// (reshuffle) parents left in `reshuffling` after all their children ended,
// stranded when the child-to-parent event is missed (a crash before
// AdvanceCompoundOrder) or never fires (a cancelled child has no such arm). It
// re-drives AdvanceCompoundOrder for each, which resumes, completes or fails
// the parent by its children's states; idempotent, since an advanced parent is
// not re-selected. Open parents are mid-dig and excluded: AdvanceCompoundOrder
// refuses one too, so what this exclusion keeps is the forensic record, a
// recovery row written only when something was rescued.
// PIN: TestAdvanceStuckReshuffleParents_ReDrivesOnlyStranded
// PIN: TestAdvanceStuckReshuffleParents_SkipsOpenParent
func (s *ReconciliationService) AdvanceStuckReshuffleParents() (int, error) {
	rows, err := s.db.Query(`
		SELECT p.id
		FROM orders p
		WHERE p.status = 'reshuffling'
		  AND NOT p.open_for_children
		  AND EXISTS (SELECT 1 FROM orders c WHERE c.parent_order_id = p.id)
		  AND NOT EXISTS (
			SELECT 1 FROM orders c
			WHERE c.parent_order_id = p.id
			  AND c.status NOT IN (` + protocol.TerminalStatusSQLList() + `)
		  )
		ORDER BY p.id
		LIMIT 100`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var parentIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		parentIDs = append(parentIDs, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	if s.advanceCompound == nil {
		// Unwired callback — never the production path (engine.New sets it), but bare
		// unit fixtures may omit it. Log + no-op rather than panic.
		if len(parentIDs) > 0 {
			s.logFn("engine: reshuffle-liveness skipped (%d stuck parents): advanceCompound callback not wired", len(parentIDs))
		}
		return 0, nil
	}

	// A finished dig hands its corridor to the order collecting the bin and
	// ends on the ordinary path, so a dig in this set is stuck in the plain
	// sense, and re-driving it is right.
	// PIN: TestAdvanceStuckReshuffleParents_RescuesADigThatNamesATarget
	advanced := 0
	for _, id := range parentIDs {
		if err := s.advanceCompound(id); err != nil {
			s.logFn("engine: re-drive stuck reshuffle parent %d: %v (skipping this pass; loop retries)", id, err)
			continue
		}
		s.logFn("engine: re-drove stuck reshuffle parent %d (all children terminal)", id)
		s.db.RecordRecoveryAction("advance_stuck_reshuffle", "order", id,
			"re-drove compound parent stranded in reshuffling with all children terminal", "system")
		advanced++
	}
	return advanced, nil
}
