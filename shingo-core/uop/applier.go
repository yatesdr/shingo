package uop

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"

	"shingo/protocol/lockcheck"
	"shingocore/domain"
	"shingocore/internal/lockorder"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/messaging"
)

const (
	// invDeltaScopeBin and invDeltaScopeBucketLevel are the
	// inventory_delta_dedup scope_kind values. The Edge writes the same values,
	// so both sides spell them from protocol (protocol.InvDeltaScopeBin).
	invDeltaScopeBin         = protocol.InvDeltaScopeBin
	invDeltaScopeBucketLevel = protocol.InvDeltaScopeBucketLevel
)

// ErrInventoryDeltaSkipped indicates the message was not applied and that this
// is not a failure: it was at or below its scope's high-water mark (a
// duplicate, a late or requeued message, or a station whose counter went
// backward), it carried a retired generation, or it started after the lift
// that ended its generation. The applier wraps it with which of those it was,
// for the log. Callers treat it as a skip (messaging.CoreDataService logs it
// at debug), not a failure.
var ErrInventoryDeltaSkipped = errors.New("inventory delta skipped")

// ManifestClearer is the part of service.BinManifestService the applier calls
// on its own transaction: the capture clear when a capture_reduction leaves
// uop_remaining at or below zero, the new generation when a station's count
// stream went backward, and the late-draw announcement. Each takes the
// caller's *sql.Tx, so its write commits or rolls back with the bin row
// update (docs/uop-architecture.md, "Manifest-clearing trigger"). It lives
// here because service imports uop.
type ManifestClearer interface {
	// ClearForReuseTx clears the bin's manifest and starts its next
	// generation, returning it. The applier passes a nil binTypeID and
	// discards the generation, which the clear announces itself.
	ClearForReuseTx(tx *sql.Tx, binID int64, binTypeID *int64, op, source string, by protocol.Declarer) (int64, error)

	// RebaseAfterEdgeRollbackTx bumps the bin's generation, count unchanged,
	// when the station counting it went backward (see atOrBelowHighWater).
	// The bump announces Core's number, which the station adopts.
	RebaseAfterEdgeRollbackTx(tx *sql.Tx, binID int64, payloadCode, station string) (int64, error)

	// NotifyBinChanged tells the Edges watching the bin, after the transaction
	// that bumped its generation committed (the bins feed's push).
	NotifyBinChanged(binID int64)

	// AnnounceLateDrawTx tells the station holding the bin its count after a
	// late draw (a window of the generation a lift ended), fenced at the bin's
	// current generation, when the bin stands at a seat; it reports whether it
	// does.
	AnnounceLateDrawTx(tx *sql.Tx, binID, epoch int64, count int) (bool, error)
}

// InventoryDeltaService applies the Edge's BinUOPDelta envelopes to
// bins.uop_remaining and its LinesideBucketLevel envelopes to Core's
// lineside_buckets mirror, each ordered in its own inventory_delta_dedup
// scope, so a capture's bin delta and its pile levels apply in either order.
// A nil binManifest turns off the capture clear, the late-draw announcement
// and the rebase after a station's counter went backward; the composition
// roots (engine, messaging) pass one.
type InventoryDeltaService struct {
	// droppedStaleEpoch and droppedPayloadMismatch count drops for the life of
	// the process (DroppedDeltaCounts, AnomalySummary). int64 first so they
	// stay 64-bit aligned for atomic ops on 32-bit builds.
	droppedStaleEpoch      int64
	droppedPayloadMismatch int64

	db          *store.DB
	binManifest ManifestClearer

	// announce addresses the reply sent when a count is discarded for
	// carrying a generation that has ended — see repairEpoch.
	announce messaging.EpochAnnounce

	// repaired is repairEpoch's debounce: bin id to the generation the last
	// reply carried and when it was queued, so a (bin, generation) is answered
	// once per repairWindow and a new generation at once. The reply can be
	// lost, and an older Edge ignores it, while the discarded counts keep
	// coming; a reply per discard would flood a station that is not listening.
	// In memory only: a restart may re-send one reply per carrier. markRepaired
	// drops expired entries on every write. Not keyed off bins.anomaly_at,
	// which keeps its first stamp across drops and would answer only the first.
	// PIN: TestQuietPlant_TheRepairDoesNotStorm, TestRepairMapIsBounded
	repairedMu lockcheck.Mutex[lockorder.UOPRepaired]
	repaired   map[int64]repairedReply
}

// repairWindow is how long a reply for one (bin, generation) holds back the
// next. At a plant's tick rate a station that ignored or lost a reply is told
// again within a minute; one that is not listening costs one message a minute
// per carrier.
const repairWindow = 60 * time.Second

// repairedReply is one debounce entry: the generation replied with, and when.
type repairedReply struct {
	epoch int64
	at    time.Time
}

// NewInventoryDeltaService constructs the delta apply service. binManifest may
// be nil (see InventoryDeltaService). announce is where the reply to a
// discarded count goes; an unwired one (zero value) turns the reply off and
// logs each drop it would have answered.
func NewInventoryDeltaService(db *store.DB, binManifest ManifestClearer, announce messaging.EpochAnnounce) *InventoryDeltaService {
	return &InventoryDeltaService{
		db:          db,
		binManifest: binManifest,
		announce:    announce,
		repaired:    make(map[int64]repairedReply),
	}
}

// repairEpoch replies to a discarded count with the bin's current generation,
// on the caller's transaction, and reports whether a reply was queued. The
// reply carries no count (protocol.BinEpochRefresh says why); it is not a
// UOPAdjustment, whose count has no absent value. It goes to station, the one
// whose count was dropped, and not at all for a carrier at no node or at a
// node that is not a seat (bins.NodeNotASeatSQL, the landing's judgement),
// where no station holds it.
// PIN: TestPinH_EpochRefreshIsAddressedToTheDroppingStation,
// TestPinH_EpochRefreshIsNotSentForABinAtStorage,
// TestPinH_EpochRefreshInAGroupGoesOnlyWhereAStationPublishesTheChild,
// TestRepairNotSentForACarrierAtNoNode
func (s *InventoryDeltaService) repairEpoch(tx *sql.Tx, station string, binID, currentEpoch int64) (bool, error) {
	if !s.announce.Wired() {
		log.Printf("stale-epoch drop bin=%d: no announce topic wired, cannot tell the station "+
			"it is behind — every count it reports for this carrier will keep being discarded", binID)
		return false, nil
	}
	if s.alreadyRepaired(binID, currentEpoch) {
		return false, nil
	}
	var nodeName string
	var notASeat bool
	if err := tx.QueryRow(
		`SELECT COALESCE((SELECT n.name FROM nodes n WHERE n.id = bins.node_id), ''), `+
			bins.NodeNotASeatSQL+` FROM bins WHERE id=$1`, binID).Scan(&nodeName, &notASeat); err != nil {
		return false, fmt.Errorf("resolve node for epoch repair bin=%d: %w", binID, err)
	}
	if nodeName == "" || notASeat {
		// The carrier is at no node, or at one no station binds at, so no
		// station is modelling it and there is nobody the reply could be for.
		// It learns the generation from the landing at its next seat.
		return false, nil
	}
	if station == "" {
		station = protocol.StationBroadcast
	}
	if err := s.announce.SendTo(tx, protocol.SubjectBinEpochRefresh, station, &protocol.BinEpochRefresh{
		BinID:        binID,
		CoreNodeName: nodeName,
		Epoch:        currentEpoch,
	}); err != nil {
		return false, fmt.Errorf("send epoch refresh bin=%d epoch=%d: %w", binID, currentEpoch, err)
	}
	return true, nil
}

// alreadyRepaired reports whether a reply for this carrier's current
// generation went out within repairWindow — see the repaired map's comment.
func (s *InventoryDeltaService) alreadyRepaired(binID, epoch int64) bool {
	s.repairedMu.Lock()
	defer s.repairedMu.Unlock()
	r, ok := s.repaired[binID]
	return ok && r.epoch == epoch && clock.Now().Sub(r.at) < repairWindow
}

// markRepaired records a queued reply, and drops every entry whose window has
// passed. Called after the commit, so a transaction that rolls back does not
// suppress the next attempt.
func (s *InventoryDeltaService) markRepaired(binID, epoch int64) {
	s.repairedMu.Lock()
	defer s.repairedMu.Unlock()
	now := clock.Now()
	if s.repaired == nil {
		s.repaired = make(map[int64]repairedReply)
	}
	for id, r := range s.repaired {
		if now.Sub(r.at) >= repairWindow {
			delete(s.repaired, id)
		}
	}
	s.repaired[binID] = repairedReply{epoch: epoch, at: now}
}

// ApplyBinUOPDelta applies a BinUOPDelta from station to bins.uop_remaining:
// what the message's running net says has not landed (effectiveDelta), or its
// delta from an Edge that sends no net. Its judgments run in the order
// docs/uop-architecture.md lists ("How Core judges a bin delta"). It returns
// ErrInventoryDeltaSkipped, wrapped with the reason, for a message it judged
// and did not apply, and an error for a bin that does not exist or a payload
// mismatch. A refused message consumes neither its seq nor its net, so with
// a running net its parts land with the next accepted message; from an older
// Edge they are lost, and the refusal row is their only record.
func (s *InventoryDeltaService) ApplyBinUOPDelta(station string, d *protocol.BinUOPDelta) error {
	if d == nil {
		return fmt.Errorf("nil BinUOPDelta")
	}
	if station == "" {
		return fmt.Errorf("BinUOPDelta missing station")
	}
	if d.BinID <= 0 {
		return fmt.Errorf("BinUOPDelta invalid bin_id: %d", d.BinID)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	scopeKey := strconv.FormatInt(d.BinID, 10)

	// One read before any guard: the bin's generation and Core's cursor in this
	// message's own scope (station, bin, wire epoch), the bin row locked.
	currentEpoch, cur, err := readBinScope(tx, station, scopeKey, d)
	if err != nil {
		return err
	}

	// At or below the high-water mark, judged before the epoch: a redelivery is
	// a duplicate whatever happened to the bin since, and a capture that
	// emptied the bin bumped its generation on the way.
	// PIN: TestRedelivery_CaptureToZeroRedeliveredIsADuplicate
	if cur.found && d.SequenceID <= cur.lastSeq {
		if done, err := s.atOrBelowHighWater(tx, station, d, currentEpoch, cur); done {
			return err
		}
	}

	// A lift ends a generation without resetting the count, so a window of the
	// generation a lift ended, or of the next while the bin is in transit, is
	// judged by time against lifted_at: started before the lift, it applies;
	// at or after, it is refused (refuseAfterLift). No start: the stale path.
	// PIN: TestApplier_AfterTheLiftATimeRule, TestApplier_APreLiftWindowAppliesAfterTheLanding
	liftEnded := false
	inTransit := cur.node == domain.TransitNodeName
	if cur.liftedAt.Valid && d.Epoch > 0 && !d.WindowStart.IsZero() &&
		(d.Epoch == currentEpoch-1 || (d.Epoch == currentEpoch && inTransit)) {
		if !d.WindowStart.Before(cur.liftedAt.Time) {
			return s.refuseAfterLift(tx, station, d, currentEpoch, cur)
		}
		liftEnded = d.Epoch == currentEpoch-1
	}
	// A retired generation is dropped, recorded and answered (repairEpoch);
	// epoch 0, the bootstrap value, is never dropped.
	// PIN: TestInventoryDelta_BinUOPDelta_StaleEpochDroppedAndAudited,
	// TestInventoryDelta_BinUOPDelta_BootstrapEpochZeroApplies, TestQuietPlant_TheDropAnswers
	switch {
	case d.Epoch > 0 && d.Epoch < currentEpoch && !liftEnded:
		var before int
		if err := tx.QueryRow(`SELECT uop_remaining FROM bins WHERE id=$1`, d.BinID).Scan(&before); err != nil {
			return fmt.Errorf("read bin %d for stale-epoch audit: %w", d.BinID, err)
		}
		var liftedAt *time.Time
		if cur.liftedAt.Valid {
			liftedAt = &cur.liftedAt.Time
		}
		metadata, err := json.Marshal(struct {
			WireEpoch   int64      `json:"wire_epoch"`
			BinEpoch    int64      `json:"bin_epoch"`
			SequenceID  int64      `json:"sequence_id"`
			Delta       int        `json:"delta"`
			WindowStart time.Time  `json:"window_start"`
			LiftedAt    *time.Time `json:"lifted_at"`
			Node        string     `json:"node"`
		}{d.Epoch, currentEpoch, d.SequenceID, d.Delta, d.WindowStart, liftedAt, cur.node})
		if err != nil {
			return fmt.Errorf("marshal stale-epoch audit metadata bin=%d: %w", d.BinID, err)
		}
		// Observation row: before == after (count unchanged), the dropped
		// delta lives in metadata. AppendBinUOPOverride is the no-paired-
		// write shape and writes the same metadata column as the normal
		// bin_uop_delta rows.
		if err := audit.AppendBinUOPOverride(tx, d.BinID, before, before,
			audit.OpStaleEpochDropped, "service/inventory_delta_service.go:staleEpoch",
			nil, d.PayloadCode, "", station, metadata); err != nil {
			return err
		}
		// The drop's permanent bin_uop_exception row: same transaction, same
		// metadata.
		if err := audit.AppendBinUOPException(tx, audit.ExcStaleEpoch, d.BinID,
			d.PayloadCode, "", station, nil, clock.Now().UTC(), &before, &before, nil,
			nil, audit.OpStaleEpochDropped, metadata); err != nil {
			return err
		}
		// Flag the carrier for a recount (count history, the bins page), as a
		// payload-mismatch drop does; anomaly_at gates no claim or dispatch
		// predicate. COALESCE keeps the first stamp.
		if _, err := tx.Exec(`UPDATE bins SET anomaly_at=COALESCE(anomaly_at, NOW()) WHERE id=$1`, d.BinID); err != nil {
			return fmt.Errorf("flag anomaly on stale-epoch drop bin=%d: %w", d.BinID, err)
		}
		// Answer the drop in the audit row's transaction, so a discarded count
		// is not recorded without the reply that ends the stall.
		repaired, err := s.repairEpoch(tx, station, d.BinID, currentEpoch)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit stale-epoch drop bin=%d: %w", d.BinID, err)
		}
		if repaired {
			s.markRepaired(d.BinID, currentEpoch)
		}
		atomic.AddInt64(&s.droppedStaleEpoch, 1)
		log.Printf("BinUOPDelta stale epoch DROPPED bin=%d wire_epoch=%d bin_epoch=%d seq=%d delta=%d window_start=%s lifted_at=%s node=%q — routed to discrepancy audit; epoch refresh sent=%t",
			d.BinID, d.Epoch, currentEpoch, d.SequenceID, d.Delta, d.WindowStart.Format(time.RFC3339Nano),
			stampOrNone(cur.liftedAt), cur.node, repaired)
		return fmt.Errorf("%w: generation %d is retired (bin at %d); recorded as a stale drop",
			ErrInventoryDeltaSkipped, d.Epoch, currentEpoch)
	case d.Epoch > currentEpoch:
		// Edge ahead of Core is a real anomaly — Core controls epoch via
		// lifecycle handlers, so Edge shouldn't see a higher value before
		// Core writes it. Possible cause: a stale Core read or a corrupt
		// Edge cache; log but still apply since the new epoch isn't worse
		// than continuing.
		log.Printf("WARN: BinUOPDelta future epoch bin=%d wire_epoch=%d bin_epoch=%d seq=%d — Edge ahead of Core",
			d.BinID, d.Epoch, currentEpoch, d.SequenceID)
	}

	// The apply rule (effectiveDelta): the message carries its scope's running
	// net and Core applies what it has not applied yet, so a message lost,
	// reordered, requeued or refused above is carried by the next that lands.
	eff := effectiveDelta(cur, d.Delta, d.Net)
	applied, err := claimDeltaSequence(tx, station, invDeltaScopeBin, scopeKey, d.Epoch, d.SequenceID, d.Net, d.WindowEnd)
	if err != nil {
		return err
	}
	if !applied {
		// Reachable: a delta that waited behind a fenced release finds its
		// sequence claimed (TestRelease_ADeltaWaitingBehindAFencedRelease, the
		// case at or below the fence). It skips rather than double-applies.
		return fmt.Errorf("%w: seq %d did not advance its scope past last_seq", ErrInventoryDeltaSkipped, d.SequenceID)
	}

	// Validate target bin and (optionally) payload code. payload_code
	// mismatch indicates the bin's payload was reassigned underneath
	// us — the in-flight delta no longer corresponds to the count
	// it was attributing change to. Reject loudly.
	var (
		havePayloadCode string
		valueBefore     int
		anomalyFlagged  bool
		binNodeID       sql.NullInt64
		liftedFrom      sql.NullInt64
	)
	err = tx.QueryRow(`SELECT payload_code, uop_remaining, anomaly_at IS NOT NULL, node_id, lifted_from_node_id FROM bins WHERE id=$1`,
		d.BinID).Scan(&havePayloadCode, &valueBefore, &anomalyFlagged, &binNodeID, &liftedFrom)
	if err == sql.ErrNoRows {
		return fmt.Errorf("BinUOPDelta target bin %d does not exist", d.BinID)
	}
	if err != nil {
		return fmt.Errorf("read bin %d: %w", d.BinID, err)
	}

	// A produce tick names what the press is filling the bin with, stronger
	// evidence than a typed label, so a label disagreement does not freeze the
	// count: at count 0 the tick binds its payload (a quiet row); with parts
	// aboard it rebinds, keeps counting and flags the bin for a recount.
	// Neither bumps delta_epoch: the carrier's count stream is still running.
	// PIN: TestApplyBinUOPDelta_FirstDeltaRebindsStaleLabelAtZero,
	// TestApplyBinUOPDelta_ProduceRebindWithInventoryKeepsCounting,
	// TestApplyBinUOPDelta_FirstDeltaBindsBlankProduceBin
	if d.Reason == protocol.ReasonProduceTick && d.PayloadCode != "" &&
		havePayloadCode != d.PayloadCode {
		if valueBefore == 0 {
			if err := bins.RecordProducedTx(tx, d.BinID, d.PayloadCode, bins.Produced{}); err != nil {
				return fmt.Errorf("bind payload on first delta bin=%d: %w", d.BinID, err)
			}
			metadata, merr := json.Marshal(struct {
				OldPayload string `json:"old_payload"`
				SequenceID int64  `json:"sequence_id"`
			}{havePayloadCode, d.SequenceID})
			if merr != nil {
				return fmt.Errorf("marshal first-delta-bind audit metadata bin=%d: %w", d.BinID, merr)
			}
			if err := audit.AppendBinUOPOverride(tx, d.BinID, valueBefore, valueBefore,
				audit.OpPayloadBoundFirstDelta, "service/inventory_delta_service.go:firstDeltaBind",
				nil, d.PayloadCode, "", station, metadata); err != nil {
				return err
			}
		} else {
			// Anomaly write rides the rebind UPDATE — same tx, same row; a
			// separate s.db write here would block on this tx's own row lock.
			if err := bins.RecordProducedTx(tx, d.BinID, d.PayloadCode, bins.Produced{FlagAnomaly: true}); err != nil {
				return fmt.Errorf("rebind payload with inventory bin=%d: %w", d.BinID, err)
			}
			metadata, merr := json.Marshal(struct {
				OldPayload        string `json:"old_payload"`
				InventoryAtRebind int    `json:"inventory_at_rebind"`
				SequenceID        int64  `json:"sequence_id"`
				Delta             int    `json:"delta"`
			}{havePayloadCode, valueBefore, d.SequenceID, d.Delta})
			if merr != nil {
				return fmt.Errorf("marshal rebind audit metadata bin=%d: %w", d.BinID, merr)
			}
			if err := audit.AppendBinUOPOverride(tx, d.BinID, valueBefore, valueBefore,
				audit.OpPayloadReboundWithInventory, "service/inventory_delta_service.go:reboundWithInventory",
				nil, d.PayloadCode, "", station, metadata); err != nil {
				return err
			}
			log.Printf("BinUOPDelta payload REBOUND with inventory bin=%d %q→%q units_aboard=%d seq=%d — counting continues; bin flagged for cycle count",
				d.BinID, havePayloadCode, d.PayloadCode, valueBefore, d.SequenceID)
		}
		havePayloadCode = d.PayloadCode
	}

	if d.PayloadCode != "" && havePayloadCode != "" && d.PayloadCode != havePayloadCode {
		// Any other mismatch is refused: a consume or capture delta does not
		// land on inventory it does not describe. The tx rolls back first,
		// leaving the seq and net unconsumed and freeing the bin-row lock the
		// observation writes on s.db would wait behind (recordRejectedDelta).
		// PIN: TestApplyBinUOPDelta_ConsumeMismatchStillRejectsButLoudly,
		// TestRunningNet_RefusedLabelThenAcceptedLabelLandsBoth
		_ = tx.Rollback()
		s.recordRejectedDelta(station, d, havePayloadCode, valueBefore, anomalyFlagged)
		return fmt.Errorf("BinUOPDelta payload mismatch bin=%d wire=%q have=%q",
			d.BinID, d.PayloadCode, havePayloadCode)
	}

	if _, err := tx.Exec(`UPDATE bins SET uop_remaining = uop_remaining + $1
		WHERE id=$2`, eff, d.BinID); err != nil {
		return fmt.Errorf("apply BinUOPDelta bin=%d delta=%d: %w", d.BinID, eff, err)
	}

	// The row's delta is what was applied, because readers that sum it (the
	// daily roll-up) must sum what moved the count; wire_delta is what the
	// message said and healed the difference. wire_epoch, bin_epoch and
	// sequence_id share the drop rows' keys, so one query reads the generation
	// of an applied and a dropped delta alike.
	// PIN: TestRunningNet_DeadLetteredMiddleHealsOnTheNext, TestInventoryDelta_AppliedDeltaRecordsItsEpoch
	metadata, err := json.Marshal(struct {
		Reason      string    `json:"reason"`
		Delta       int       `json:"delta"`
		WireDelta   int       `json:"wire_delta"`
		Healed      int       `json:"healed"`
		Net         *int64    `json:"net,omitempty"`
		SequenceID  int64     `json:"sequence_id"`
		WireEpoch   int64     `json:"wire_epoch"`
		BinEpoch    int64     `json:"bin_epoch"`
		WindowStart time.Time `json:"window_start"`
		WindowEnd   time.Time `json:"window_end"`
	}{
		Reason:      string(d.Reason),
		Delta:       eff,
		WireDelta:   d.Delta,
		Healed:      eff - d.Delta,
		Net:         d.Net,
		SequenceID:  d.SequenceID,
		WireEpoch:   d.Epoch,
		BinEpoch:    currentEpoch,
		WindowStart: d.WindowStart,
		WindowEnd:   d.WindowEnd,
	})
	if err != nil {
		return fmt.Errorf("marshal BinUOPDelta audit metadata bin=%d: %w", d.BinID, err)
	}
	// node_id is the bin's node as this tx read it, the grain a per-node rate
	// needs and no later join recovers; NULL for a carrier at no node. A window
	// of the generation a lift ended is booked at lifted_from_node_id when the
	// lift recorded one. reason is a column so the rate filters without JSON.
	// PIN: TestApplyBinUOPDelta_StampsTheBinsNodeOnTheLedgerRow, TestApplyBinUOPDelta_NoNodeStampsNull,
	// TestApplier_ALateDrawIsBookedAtTheLiftsNode, TestInventoryDelta_BinUOPDelta_AppliesToAuthoritative
	if liftEnded && liftedFrom.Valid {
		binNodeID = liftedFrom
	}
	if _, err := tx.Exec(`INSERT INTO bin_uop_ledger
		(bin_id, before_uop, after_uop, op, source, payload_code, station_uid, metadata, node_id, reason)
		VALUES ($1, $2, $3, 'bin_uop_delta', 'service/inventory_delta_service.go', $4, $5, $6, $7, $8)`,
		d.BinID, valueBefore, valueBefore+eff,
		d.PayloadCode, station, string(metadata), binNodeID, string(d.Reason),
	); err != nil {
		return fmt.Errorf("audit BinUOPDelta bin=%d: %w", d.BinID, err)
	}

	// bin_uop_exception: a crossing (>= 0 to < 0) opens a negative_crossing
	// row, a recovery closes it and folds its deepest, a continuation writes
	// nothing. The raw delta rows age out (docs/data-model.md); these do not.
	// PIN: TestExceptionLedger_CrossingAndRecoveryLifecycle
	newValue := valueBefore + eff
	switch {
	case valueBefore >= 0 && newValue < 0:
		if err := audit.AppendBinUOPException(tx, audit.ExcNegativeCrossing, d.BinID,
			d.PayloadCode, "", station, nil, clock.Now().UTC(), &valueBefore, &newValue, nil,
			nil, "bin_uop_delta", metadata); err != nil {
			return err
		}
	case valueBefore < 0 && newValue >= 0:
		if err := audit.RecoverBinUOPOpenCrossing(tx, d.BinID, clock.Now().UTC()); err != nil {
			return err
		}
	}

	// A capture_reduction (PULL PARTS LINESIDE) that leaves the count at or
	// below zero clears the manifest in this transaction; a consume tick to
	// zero does not, since an overpacked bin can still hold parts. A
	// redelivery was turned away above (docs/uop-architecture.md,
	// "Manifest-clearing trigger").
	// PIN: TestApplyBinUOPDelta_CaptureReductionOverpackToNegativeFiresClear,
	// TestApplyBinUOPDelta_ConsumeTickToZeroDoesNotFireClearForReuse
	clearedAtZero := false
	if d.Reason == protocol.ReasonCaptureReduction && newValue <= 0 && s.binManifest != nil {
		clearedAtZero = true
		// The new generation is discarded: the clear announces it itself, in
		// this transaction (BinManifestService.bumpEpoch). DeclaredByLifecycle:
		// the applier concluded the carrier is empty, nobody declared it, so
		// the station does not bind an empty slot to it.
		if _, err := s.binManifest.ClearForReuseTx(tx, d.BinID, nil,
			audit.OpReleasedCaptureEmpty,
			"service/inventory_delta_service.go:ApplyBinUOPDelta",
			protocol.DeclaredByLifecycle); err != nil {
			return fmt.Errorf("clear manifest on capture_reduction zero bin=%d: %w", d.BinID, err)
		}
	}

	// A late draw at another seat is told to it: a window of the generation a
	// lift ended, applied after the cart landed at a seat, changed the count
	// that seat bound at the landing, so the station is sent Core's count in
	// this transaction (AnnounceLateDrawTx) and the bins feed is pushed after
	// the commit.
	lateAtSeat := false
	if liftEnded && !clearedAtZero && s.binManifest != nil {
		at, err := s.binManifest.AnnounceLateDrawTx(tx, d.BinID, currentEpoch, newValue)
		if err != nil {
			return err
		}
		lateAtSeat = at
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit BinUOPDelta bin=%d: %w", d.BinID, err)
	}
	if clearedAtZero || lateAtSeat {
		s.binManifest.NotifyBinChanged(d.BinID)
	}
	return nil
}

// recordRejectedDelta makes a payload-mismatch drop visible: one
// bin_uop_ledger observation row per dropped delta (before == after, the
// quantity in metadata, the stale drop's shape, so a later cycle count can
// sum what was missed), its bin_uop_exception row, and the bin's anomaly
// flag, set once. It runs on s.db after the caller rolled its transaction
// back, so the refused delta keeps its dedup seq. Best-effort: a failed write
// logs and does not mask the refusal. anomaly_at is read by count history and
// the bins page and feeds no claim predicate (BinUnavailableReason).
func (s *InventoryDeltaService) recordRejectedDelta(station string, d *protocol.BinUOPDelta, havePayloadCode string, valueBefore int, anomalyFlagged bool) {
	metadata, err := json.Marshal(struct {
		WirePayload string `json:"wire_payload"`
		BinPayload  string `json:"bin_payload"`
		SequenceID  int64  `json:"sequence_id"`
		Delta       int    `json:"delta"`
	}{d.PayloadCode, havePayloadCode, d.SequenceID, d.Delta})
	if err != nil {
		log.Printf("marshal rejected-delta audit metadata bin=%d: %v", d.BinID, err)
		return
	}
	if err := audit.AppendBinUOPOverride(s.db.DB, d.BinID, valueBefore, valueBefore,
		audit.OpPayloadMismatchDropped, "service/inventory_delta_service.go:payloadMismatch",
		nil, d.PayloadCode, "", station, metadata); err != nil {
		log.Printf("audit rejected delta bin=%d: %v", d.BinID, err)
	}
	// The drop's permanent row, best-effort the same way.
	if err := audit.AppendBinUOPException(s.db.DB, audit.ExcPayloadMismatch, d.BinID,
		d.PayloadCode, "", station, nil, clock.Now().UTC(), &valueBefore, &valueBefore, nil,
		nil, audit.OpPayloadMismatchDropped, metadata); err != nil {
		log.Printf("audit rejected-delta exception bin=%d: %v", d.BinID, err)
	}
	if !anomalyFlagged {
		if err := s.db.MarkBinAnomaly(d.BinID); err != nil {
			log.Printf("mark anomaly for rejected delta bin=%d: %v", d.BinID, err)
		}
	}
	atomic.AddInt64(&s.droppedPayloadMismatch, 1)
}

// DroppedDeltaCounts returns the process-lifetime dropped-delta tallies split by
// reason. A payload-mismatch drop means a bin's label changed under an
// in-flight delta; a stale-epoch drop means a station is behind a generation,
// and its drops should stop once repairEpoch's reply lands.
func (s *InventoryDeltaService) DroppedDeltaCounts() (staleEpoch, payloadMismatch int64) {
	return atomic.LoadInt64(&s.droppedStaleEpoch), atomic.LoadInt64(&s.droppedPayloadMismatch)
}

// AnomalyDeltaSummary is the read-only rollup behind count history's alerts
// banner (GET /api/inventory/anomaly-summary). The drop counters are
// process-lifetime tallies; the three bin counts are live queries.
type AnomalyDeltaSummary struct {
	DroppedStaleEpoch      int64 `json:"dropped_stale_epoch"`
	DroppedPayloadMismatch int64 `json:"dropped_payload_mismatch"`
	// RejectedDeltaBins is the count of non-retired bins flagged anomaly_at —
	// carriers whose deltas are being refused (payload mismatch or stale epoch).
	RejectedDeltaBins int `json:"rejected_delta_bins"`
	// StaleStagedBins is the count of bins staged past their own
	// staged_expires_at; a bin staged with no expiry is not counted. Staging
	// writes no expiry, so only an old stamp counts (docs/data-model.md, Bin).
	StaleStagedBins int `json:"stale_staged_bins"`
	// UndeclaredCarrierBins is the count of carriers holding a payload their bin
	// type is not declared to carry: the produce door records them rather than
	// refusing, the parts being in the bin already, and no sourcing reader
	// fetches them, so this count is the rule's watcher. It composes the
	// fragment /material-flags and the sourcing reason read
	// (bins.BinInUndeclaredCarrierSQL), so the three agree. Retired carriers
	// count too: one still holding a payload is itself a finding.
	UndeclaredCarrierBins int `json:"undeclared_carrier_bins"`
}

// AnomalySummary computes the read-only anomaly rollup for the inventory page.
// Never mutates; safe to call on every poll.
func (s *InventoryDeltaService) AnomalySummary() (AnomalyDeltaSummary, error) {
	out := AnomalyDeltaSummary{
		DroppedStaleEpoch:      atomic.LoadInt64(&s.droppedStaleEpoch),
		DroppedPayloadMismatch: atomic.LoadInt64(&s.droppedPayloadMismatch),
	}
	// staged_expires_at is written from the injected clock, so it is compared
	// against that clock, not NOW(). The page polls this, so all three counts
	// ride one round trip.
	if err := s.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM bins WHERE anomaly_at IS NOT NULL AND status != 'retired'),
		(SELECT COUNT(*) FROM bins WHERE status='staged' AND staged_expires_at IS NOT NULL AND staged_expires_at < $1::timestamptz),
		(SELECT COUNT(*) FROM bins b WHERE `+bins.BinInUndeclaredCarrierSQL+`)
	`, clock.Now().UTC()).Scan(&out.RejectedDeltaBins, &out.StaleStagedBins, &out.UndeclaredCarrierBins); err != nil {
		return out, fmt.Errorf("anomaly summary counts: %w", err)
	}
	return out, nil
}

// RejectedDeltaBin names one carrier whose deltas are being refused, for the
// drill-down behind count history's "carriers flagged for a recount" banner:
// which part, which carrier and why, where the summary gives only a count.
type RejectedDeltaBin struct {
	BinID       int64      `json:"bin_id"`
	BinLabel    string     `json:"bin_label"`
	NodeName    string     `json:"node_name"`
	PayloadCode string     `json:"payload_code"`
	AnomalyAt   time.Time  `json:"anomaly_at"`
	Reason      string     `json:"reason"`         // stale_epoch_dropped | payload_mismatch_dropped | "" if no audit row
	LastReject  *time.Time `json:"last_reject_at"` // most recent drop of either reason
	DropCount   int        `json:"drop_count"`     // total drops recorded for this bin
}

// RejectedDeltaDetail lists every non-retired bin flagged anomaly_at — the
// carriers whose BinUOPDeltas the applier is dropping (stale epoch or payload
// mismatch) — with the node, payload/part, when it was flagged, the latest drop
// reason + time, and how many drops it has logged. Pure read; ordered newest
// flag first. This is the click target behind the summary count so the operator
// can see WHICH carrier to cycle-count instead of just a number.
func (s *InventoryDeltaService) RejectedDeltaDetail() ([]RejectedDeltaBin, error) {
	rows, err := s.db.Query(`SELECT b.id, COALESCE(b.label,''), COALESCE(n.name,''),
		COALESCE(b.payload_code,''), b.anomaly_at,
		(SELECT a.op FROM bin_uop_ledger a
		   WHERE a.bin_id=b.id AND a.op IN ('stale_epoch_dropped','payload_mismatch_dropped')
		   ORDER BY a.applied_at DESC LIMIT 1),
		(SELECT MAX(a.applied_at) FROM bin_uop_ledger a
		   WHERE a.bin_id=b.id AND a.op IN ('stale_epoch_dropped','payload_mismatch_dropped')),
		(SELECT COUNT(*) FROM bin_uop_ledger a
		   WHERE a.bin_id=b.id AND a.op IN ('stale_epoch_dropped','payload_mismatch_dropped'))
		FROM bins b
		LEFT JOIN nodes n ON n.id=b.node_id
		WHERE b.anomaly_at IS NOT NULL AND b.status != 'retired'
		ORDER BY b.anomaly_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("rejected-delta detail: %w", err)
	}
	defer rows.Close()
	var out []RejectedDeltaBin
	for rows.Next() {
		var b RejectedDeltaBin
		var reason sql.NullString
		var last sql.NullTime
		if err := rows.Scan(&b.BinID, &b.BinLabel, &b.NodeName, &b.PayloadCode,
			&b.AnomalyAt, &reason, &last, &b.DropCount); err != nil {
			return nil, fmt.Errorf("scan rejected-delta row: %w", err)
		}
		b.Reason = reason.String
		if last.Valid {
			b.LastReject = &last.Time
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ApplyLinesideBucketLevel sets Core's mirror of one lineside pile row
// (core_node_name, payload_code, state) to the Edge's level, deleting it at 0;
// the Edge is a pile's only writer, so a lost level is replaced by the next.
// The dedup row is per station (SequenceID is the Edge's counter); the pile row
// is not, and station rides along as the last reporter. A level at or below
// the row's high-water seq is skipped (ErrInventoryDeltaSkipped, wrapped)
// unless its window ends later than any applied: a restored Edge, whose level
// applies and re-anchors the seq. Drained on an active row writes one
// lineside_drain_ledger row. A core node name Core does not know is refused.
// PIN: TestBucketLevel_OneNodeOneRowAcrossStations, TestBucketLevel_RestoredEdgeAppliesAndReanchors,
// TestBucketLevel_DrainedWritesOneLedgerRow, TestBucketLevel_RefusesWhatItCannotPlace
func (s *InventoryDeltaService) ApplyLinesideBucketLevel(station string, l *protocol.LinesideBucketLevel) error {
	nodeID, err := s.validateBucketLevel(station, l)
	if err != nil {
		return err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	scopeKey := bucketLevelScopeKey(l.CoreNodeName, l.PayloadCode, l.State)
	applied, cur, err := claimBucketSequence(tx, station, scopeKey, l.SequenceID, l.WindowEnd)
	if err != nil {
		return err
	}
	if !applied {
		if !cur.wentBackward(l.SequenceID, l.WindowEnd) {
			return fmt.Errorf("%w: seq %d at or below last_seq %d: a duplicate or a late level",
				ErrInventoryDeltaSkipped, l.SequenceID, cur.lastSeq)
		}
		if err := reanchorBucketSequence(tx, station, scopeKey, l.SequenceID, l.WindowEnd); err != nil {
			return err
		}
		log.Printf("LinesideBucketLevel EDGE RESTORED station=%s node=%s payload=%s state=%s seq=%d last_seq=%d "+
			"window_end=%s applied_window_end=%s — the station's counter went backward; level applied, seq re-anchored",
			station, l.CoreNodeName, l.PayloadCode, l.State, l.SequenceID, cur.lastSeq,
			l.WindowEnd.Format(time.RFC3339Nano), cur.appliedWindowEnd.Time.Format(time.RFC3339Nano))
	}

	if err := setBucketLevel(tx, station, l); err != nil {
		return err
	}

	if l.Drained > 0 && l.State == protocol.LinesideBucketActive {
		if _, err := tx.Exec(`INSERT INTO lineside_drain_ledger (node_id, payload_code, before_qty, after_qty)
			VALUES ($1, $2, $3, $4)`,
			nodeID, l.PayloadCode, l.Qty+l.Drained, l.Qty); err != nil {
			return fmt.Errorf("audit lineside drain core_node_name=%q payload=%q: %w",
				l.CoreNodeName, l.PayloadCode, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit LinesideBucketLevel core_node_name=%q payload=%q state=%s: %w",
			l.CoreNodeName, l.PayloadCode, l.State, err)
	}
	return nil
}

// validateBucketLevel checks a level's fields and resolves its core node name
// to the node id the drain ledger records.
func (s *InventoryDeltaService) validateBucketLevel(station string, l *protocol.LinesideBucketLevel) (int64, error) {
	switch {
	case l == nil:
		return 0, fmt.Errorf("nil LinesideBucketLevel")
	case station == "":
		return 0, fmt.Errorf("LinesideBucketLevel missing station")
	case l.CoreNodeName == "":
		return 0, fmt.Errorf("LinesideBucketLevel missing core_node_name (station=%s payload=%q)", station, l.PayloadCode)
	case l.PayloadCode == "":
		return 0, fmt.Errorf("LinesideBucketLevel missing payload_code (station=%s core_node_name=%s)", station, l.CoreNodeName)
	case l.State != protocol.LinesideBucketActive && l.State != protocol.LinesideBucketStranded:
		return 0, fmt.Errorf("LinesideBucketLevel state %q is neither %q nor %q (station=%s core_node_name=%s payload=%q)",
			l.State, protocol.LinesideBucketActive, protocol.LinesideBucketStranded, station, l.CoreNodeName, l.PayloadCode)
	case l.Qty < 0 || l.Drained < 0:
		return 0, fmt.Errorf("LinesideBucketLevel qty %d / drained %d below zero (station=%s core_node_name=%s payload=%q)",
			l.Qty, l.Drained, station, l.CoreNodeName, l.PayloadCode)
	}
	node, err := s.db.GetNodeByName(l.CoreNodeName)
	if err != nil {
		return 0, fmt.Errorf("LinesideBucketLevel core_node_name=%q does not resolve to a Core node (station=%s payload=%q): %w",
			l.CoreNodeName, station, l.PayloadCode, err)
	}
	return node.ID, nil
}

// setBucketLevel writes one level in one statement: a positive Qty upserts the
// row to it, 0 deletes the row. The conflict target is the physical pile, never
// the station, which rides along as the last reporter.
func setBucketLevel(tx *sql.Tx, station string, l *protocol.LinesideBucketLevel) error {
	var err error
	if l.Qty > 0 {
		_, err = tx.Exec(`INSERT INTO lineside_buckets (station_uid, core_node_name, payload_code, state, qty)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (core_node_name, payload_code, state)
			DO UPDATE SET qty = EXCLUDED.qty, station_uid = EXCLUDED.station_uid, updated_at = NOW()`,
			station, l.CoreNodeName, l.PayloadCode, string(l.State), l.Qty)
	} else {
		_, err = tx.Exec(`DELETE FROM lineside_buckets
			WHERE core_node_name=$1 AND payload_code=$2 AND state=$3`,
			l.CoreNodeName, l.PayloadCode, string(l.State))
	}
	if err != nil {
		return fmt.Errorf("set lineside bucket level core_node_name=%q payload=%q state=%s qty=%d: %w",
			l.CoreNodeName, l.PayloadCode, l.State, l.Qty, err)
	}
	return nil
}

// scopeCursor is Core's position in one count-message scope before the
// message in hand: whether a dedup row exists, the highest seq applied, the
// running net that seq carried (NULL when the row has only ever applied
// messages without one), and the latest Edge-time window end applied.
type scopeCursor struct {
	found            bool
	lastSeq          int64
	appliedNet       sql.NullInt64
	appliedWindowEnd sql.NullTime
	// liftedAt is the bin's lifted_at, read in the same statement: set when its
	// latest generation change was a lift, NULL once any other bump follows.
	// Bin-level, not scope-level; it rides here because readBinScope is the
	// one read the apply takes.
	liftedAt sql.NullTime
	// node is the name of the node the bin stands at, from the same statement
	// ("" for none): the after-lift refusal of a current-generation window
	// holds only while the bin is in transit.
	node string
	// binCount is the bin's uop_remaining as read, for the after_lift
	// observation row (no second read).
	binCount int
}

// effectiveDelta is the apply rule:
//
//	eff = row absent ? net : (applied_net IS NULL ? delta : net - applied_net)
//
// and delta for a message with no net (an older Edge). A row with a NULL
// applied_net has applied messages without a net, so the first net it sees
// covers counts the row already holds: that message applies its delta, and the
// claim anchors applied_net to its net. An absent row has applied nothing, so
// the whole net is new.
// PIN: TestRunningNet_NullAnchorAppliesDeltaThenNet, TestRunningNet_AbsentRowAppliesTheNet
func effectiveDelta(cur scopeCursor, wireDelta int, net *int64) int {
	switch {
	case net == nil:
		return wireDelta
	case !cur.found:
		return int(*net)
	case !cur.appliedNet.Valid:
		return wireDelta
	default:
		return int(*net - cur.appliedNet.Int64)
	}
}

// wentBackward reports the rollback shape: a message at or below the scope's
// last applied seq whose window ends after every window applied. A duplicate
// carries the same window and a late or reordered message an earlier one; new
// counts under old seqs come from a station whose seq table went backward (a
// restore or a reinstall). PIN: TestRunningNet_P0d_RestoreIsDetectedAndBumps
//
// The wire time is truncated to Postgres's microsecond before comparing, or a
// duplicate's nanoseconds would read as later than the stored copy of itself.
// A Pi clock stepped back by more than the backup's age hides a rollback (a
// miss, never a false alarm).
func (c scopeCursor) wentBackward(seq int64, windowEnd time.Time) bool {
	return c.found && seq <= c.lastSeq && c.appliedWindowEnd.Valid &&
		windowEnd.Truncate(time.Microsecond).After(c.appliedWindowEnd.Time)
}

// stampOrNone formats an optional stamp for a log line.
func stampOrNone(t sql.NullTime) string {
	if !t.Valid {
		return "none"
	}
	return t.Time.Format(time.RFC3339Nano)
}

// readBinScope reads the bin's current generation and Core's cursor in the
// message's own scope, (station, bin, wire epoch), in one statement, and locks
// the bin row. The lock is what the apply takes anyway at its UPDATE; taking
// it here should serialize applies for the bin across this read and the claim.
// The cursor is joined, not locked, so a read that waited on the bin's lock can
// read the cursor from before the other apply's claim: the past-the-fence case
// of TestRelease_ADeltaWaitingBehindAFencedRelease, red and skipped unless
// SHINGO_KNOWN_RED=1 (one inbound reader of the orders topic should keep it
// from a plant: TestCoreReadsTheOrdersTopicOnOneReader, engine).
func readBinScope(tx *sql.Tx, station, scopeKey string, d *protocol.BinUOPDelta) (int64, scopeCursor, error) {
	var (
		epoch   int64
		cur     scopeCursor
		lastSeq sql.NullInt64
	)
	err := tx.QueryRow(`SELECT b.delta_epoch, dd.last_seq, dd.applied_net, dd.applied_window_end, b.lifted_at, b.uop_remaining,
		       COALESCE((SELECT n.name FROM nodes n WHERE n.id = b.node_id), '')
		FROM bins b
		LEFT JOIN inventory_delta_dedup dd
		  ON dd.station_uid=$2 AND dd.scope_kind=$3 AND dd.scope_key=$4 AND dd.epoch=$5
		WHERE b.id=$1
		FOR UPDATE OF b`,
		d.BinID, station, invDeltaScopeBin, scopeKey, d.Epoch).Scan(&epoch, &lastSeq, &cur.appliedNet, &cur.appliedWindowEnd, &cur.liftedAt, &cur.binCount, &cur.node)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, cur, fmt.Errorf("BinUOPDelta target bin %d does not exist", d.BinID)
	}
	if err != nil {
		return 0, cur, fmt.Errorf("read bin %d generation and delta scope: %w", d.BinID, err)
	}
	cur.found, cur.lastSeq = lastSeq.Valid, lastSeq.Int64
	return epoch, cur, nil
}

// atOrBelowHighWater decides a message whose seq its scope has already passed.
// done=false means "not decided here": the message carries a retired
// generation and belongs to the stale-epoch guard.
//
//   - Its window is not newer than what was applied: a duplicate, or a late,
//     reordered or requeued message. Skipped with no row. When the scope's
//     messages carry a net this loses nothing — the message that passed it
//     carried its count. When they do not (an older Edge), its count is lost,
//     and the error says so for the log.
//   - Its window IS newer (wentBackward) on the bin's live generation: the
//     station's counter went backward. Recorded as an edge_rollback exception,
//     and the bin's generation is bumped so the station adopts Core's number
//     under a fresh scope. Its count is not applied: a stream that went
//     backward cannot say which of its counts Core already has.
//   - Its window is newer on a RETIRED generation: the stale-epoch guard
//     records it as a stale drop, which is what it is, and tells the station.
//   - Its window is newer on generation 0 or on a generation ahead of Core's:
//     skipped. Bumping cannot fence generation 0 (it always applies), and a
//     generation Core has not issued is not one it can end.
func (s *InventoryDeltaService) atOrBelowHighWater(tx *sql.Tx, station string, d *protocol.BinUOPDelta, currentEpoch int64, cur scopeCursor) (bool, error) {
	backward := cur.wentBackward(d.SequenceID, d.WindowEnd)
	switch {
	case backward && d.Epoch > 0 && d.Epoch == currentEpoch:
		return true, s.recordEdgeRollback(tx, station, d, cur)
	case backward && d.Epoch > 0 && d.Epoch < currentEpoch:
		return false, nil
	case backward:
		return true, fmt.Errorf("%w: seq %d at or below last_seq %d with a newer window, on generation %d (bin at %d): "+
			"the station's counter went backward, and this generation cannot be fenced", ErrInventoryDeltaSkipped,
			d.SequenceID, cur.lastSeq, d.Epoch, currentEpoch)
	case d.Net != nil && cur.appliedNet.Valid:
		return true, fmt.Errorf("%w: seq %d at or below last_seq %d: a duplicate or a late message, carried by the running net",
			ErrInventoryDeltaSkipped, d.SequenceID, cur.lastSeq)
	default:
		return true, fmt.Errorf("%w: seq %d at or below last_seq %d: a duplicate, or a late message whose count no net carries",
			ErrInventoryDeltaSkipped, d.SequenceID, cur.lastSeq)
	}
}

// refuseAfterLift refuses a window that started at or after the lift that
// ended its generation: one observation row on the caller's transaction, then
// commit. No exception row, no anomaly_at, no epoch
// refresh: it is the rule working, not a station behind — the Edge moves
// these ticks itself when the pickup reaches it. Like every refusal, it
// consumes neither the seq nor the net. Returns ErrInventoryDeltaSkipped
// (wrapped).
func (s *InventoryDeltaService) refuseAfterLift(tx *sql.Tx, station string, d *protocol.BinUOPDelta, currentEpoch int64, cur scopeCursor) error {
	metadata, err := json.Marshal(struct {
		WireEpoch   int64     `json:"wire_epoch"`
		BinEpoch    int64     `json:"bin_epoch"`
		SequenceID  int64     `json:"sequence_id"`
		Delta       int       `json:"delta"`
		WindowStart time.Time `json:"window_start"`
		LiftedAt    time.Time `json:"lifted_at"`
	}{d.Epoch, currentEpoch, d.SequenceID, d.Delta, d.WindowStart, cur.liftedAt.Time})
	if err != nil {
		return fmt.Errorf("marshal after-lift metadata bin=%d: %w", d.BinID, err)
	}
	if err := audit.AppendBinUOPOverride(tx, d.BinID, cur.binCount, cur.binCount,
		audit.OpAfterLift, "uop/applier.go:afterLift", nil, d.PayloadCode, "", station, metadata); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit after-lift refusal bin=%d: %w", d.BinID, err)
	}
	log.Printf("BinUOPDelta after lift REFUSED bin=%d wire_epoch=%d bin_epoch=%d seq=%d delta=%d window_start=%s lifted_at=%s",
		d.BinID, d.Epoch, currentEpoch, d.SequenceID, d.Delta,
		d.WindowStart.Format(time.RFC3339Nano), cur.liftedAt.Time.Format(time.RFC3339Nano))
	return fmt.Errorf("%w: seq %d started at or after the lift that ended generation %d; the station moves it",
		ErrInventoryDeltaSkipped, d.SequenceID, d.Epoch)
}

// recordEdgeRollback writes the edge_rollback exception and starts the bin's
// next generation, on the caller's transaction, then commits it. Returns
// ErrInventoryDeltaSkipped (wrapped): the message itself is not applied.
func (s *InventoryDeltaService) recordEdgeRollback(tx *sql.Tx, station string, d *protocol.BinUOPDelta, cur scopeCursor) error {
	if s.binManifest == nil {
		return fmt.Errorf("%w: seq %d at or below last_seq %d with a newer window — the station's counter went backward, "+
			"and no manifest service is wired to start a new generation", ErrInventoryDeltaSkipped, d.SequenceID, cur.lastSeq)
	}
	var appliedNet *int64
	if cur.appliedNet.Valid {
		appliedNet = &cur.appliedNet.Int64
	}
	detail, err := json.Marshal(struct {
		SequenceID       int64     `json:"sequence_id"`
		LastSeq          int64     `json:"last_seq"`
		WireEpoch        int64     `json:"wire_epoch"`
		WindowEnd        time.Time `json:"window_end"`
		AppliedWindowEnd time.Time `json:"applied_window_end"`
		WireDelta        int       `json:"wire_delta"`
		Net              *int64    `json:"net,omitempty"`
		AppliedNet       *int64    `json:"applied_net,omitempty"`
	}{d.SequenceID, cur.lastSeq, d.Epoch, d.WindowEnd, cur.appliedWindowEnd.Time, d.Delta, d.Net, appliedNet})
	if err != nil {
		return fmt.Errorf("marshal edge-rollback detail bin=%d: %w", d.BinID, err)
	}
	var count int
	if err := tx.QueryRow(`SELECT uop_remaining FROM bins WHERE id=$1`, d.BinID).Scan(&count); err != nil {
		return fmt.Errorf("read bin %d for edge-rollback exception: %w", d.BinID, err)
	}
	if err := audit.AppendBinUOPException(tx, audit.ExcEdgeRollback, d.BinID, d.PayloadCode, "", station, nil,
		clock.Now().UTC(), &count, &count, nil, nil, audit.OpEdgeRollback, detail); err != nil {
		return err
	}
	newEpoch, err := s.binManifest.RebaseAfterEdgeRollbackTx(tx, d.BinID, d.PayloadCode, station)
	if err != nil {
		return fmt.Errorf("rebase bin %d after edge rollback: %w", d.BinID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit edge rollback bin=%d: %w", d.BinID, err)
	}
	s.binManifest.NotifyBinChanged(d.BinID)
	log.Printf("BinUOPDelta EDGE ROLLBACK bin=%d station=%s seq=%d last_seq=%d window_end=%s applied_window_end=%s — "+
		"the station's counter went backward; generation %d -> %d, count %d stands",
		d.BinID, station, d.SequenceID, cur.lastSeq, d.WindowEnd.Format(time.RFC3339Nano),
		cur.appliedWindowEnd.Time.Format(time.RFC3339Nano), d.Epoch, newEpoch, count)
	return fmt.Errorf("%w: seq %d: the station's counter went backward; bin %d moved to generation %d",
		ErrInventoryDeltaSkipped, d.SequenceID, d.BinID, newEpoch)
}

// nullWindowEnd is the window end as the dedup row stores it: NULL for a
// message that carried none.
func nullWindowEnd(t time.Time) sql.NullTime {
	return sql.NullTime{Time: t, Valid: !t.IsZero()}
}

// nullNet is the running net as the dedup row stores it.
func nullNet(net *int64) sql.NullInt64 {
	if net == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *net, Valid: true}
}

// claimDeltaSequence advances a scope's dedup row past seq, inside the
// caller's transaction: last_seq to seq, applied_net to the net the message
// carried (unchanged when it carried none, so an older Edge's message leaves
// a NULL anchor NULL), and applied_window_end to the later of the stored and
// the carried window end. It reports whether the row advanced. The key holds
// the epoch, so each generation starts its own row and an old seq counter
// cannot shadow a new generation's first deltas. The DO UPDATE's WHERE keeps
// last_seq a high-water mark: the order guard, which with a running net loses
// nothing, the message that passed it having carried its count.
func claimDeltaSequence(tx *sql.Tx, station, scopeKind, scopeKey string, epoch, seq int64, net *int64, windowEnd time.Time) (bool, error) {
	res, err := tx.Exec(`
		INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_net, applied_window_end, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT (station_uid, scope_kind, scope_key, epoch)
		DO UPDATE SET last_seq = EXCLUDED.last_seq,
			applied_net = COALESCE(EXCLUDED.applied_net, inventory_delta_dedup.applied_net),
			applied_window_end = GREATEST(EXCLUDED.applied_window_end, inventory_delta_dedup.applied_window_end),
			updated_at = NOW()
		WHERE inventory_delta_dedup.last_seq < EXCLUDED.last_seq`,
		station, scopeKind, scopeKey, epoch, seq, nullNet(net), nullWindowEnd(windowEnd))
	if err != nil {
		return false, fmt.Errorf("dedup upsert station=%s scope=%s/%s epoch=%d seq=%d: %w",
			station, scopeKind, scopeKey, epoch, seq, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// claimBucketSequence advances a pile level's dedup row (epoch 0) past seq and
// returns the cursor as it stood before, read in a CTE beside the UPSERT in the
// same statement. Seq only: a level replaces the row, so it carries no net.
// No row lock precedes it, unlike the bin path, because a pile may have no row
// to lock. Core reads the orders topic on one reader, so two applies for one
// scope should not overlap (TestCoreReadsTheOrdersTopicOnOneReader); if they
// did, an UPSERT that updated a row the snapshot lacked is refused rather than
// applied with a wrong cursor, and the row's next level carries the pile.
func claimBucketSequence(tx *sql.Tx, station, scopeKey string, seq int64, windowEnd time.Time) (bool, scopeCursor, error) {
	var (
		cur      scopeCursor
		inserted sql.NullBool
		lastSeq  sql.NullInt64
	)
	err := tx.QueryRow(`
		WITH prior AS (
			SELECT last_seq, applied_window_end FROM inventory_delta_dedup
			WHERE station_uid=$1 AND scope_kind=$2 AND scope_key=$3 AND epoch=0
		), up AS (
			INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_window_end, updated_at)
			VALUES ($1, $2, $3, 0, $4, $5, NOW())
			ON CONFLICT (station_uid, scope_kind, scope_key, epoch)
			DO UPDATE SET last_seq = EXCLUDED.last_seq,
				applied_window_end = GREATEST(EXCLUDED.applied_window_end, inventory_delta_dedup.applied_window_end),
				updated_at = NOW()
			WHERE inventory_delta_dedup.last_seq < EXCLUDED.last_seq
			RETURNING (xmax = 0) AS inserted
		)
		SELECT (SELECT inserted FROM up), (SELECT last_seq FROM prior), (SELECT applied_window_end FROM prior)`,
		station, invDeltaScopeBucketLevel, scopeKey, seq, nullWindowEnd(windowEnd)).
		Scan(&inserted, &lastSeq, &cur.appliedWindowEnd)
	if err != nil {
		return false, cur, fmt.Errorf("dedup upsert station=%s scope=%s/%s seq=%d: %w",
			station, invDeltaScopeBucketLevel, scopeKey, seq, err)
	}
	cur.found, cur.lastSeq = lastSeq.Valid, lastSeq.Int64
	if inserted.Valid && !inserted.Bool && !cur.found {
		return false, cur, fmt.Errorf("dedup upsert station=%s scope=%s/%s seq=%d: the row appeared under a concurrent apply; "+
			"not applied, the row's next level carries the pile", station, invDeltaScopeBucketLevel, scopeKey, seq)
	}
	return inserted.Valid, cur, nil
}

// reanchorBucketSequence moves a level scope's dedup row DOWN to a restored
// Edge's seq and window, so that Edge's next levels, numbered from where its
// restored counter stands, apply. Only for the wentBackward shape: a lower seq
// with a later window.
func reanchorBucketSequence(tx *sql.Tx, station, scopeKey string, seq int64, windowEnd time.Time) error {
	if _, err := tx.Exec(`UPDATE inventory_delta_dedup
		SET last_seq = $4, applied_window_end = $5, updated_at = NOW()
		WHERE station_uid=$1 AND scope_kind=$2 AND scope_key=$3 AND epoch=0`,
		station, invDeltaScopeBucketLevel, scopeKey, seq, nullWindowEnd(windowEnd)); err != nil {
		return fmt.Errorf("re-anchor dedup station=%s scope=%s/%s seq=%d: %w",
			station, invDeltaScopeBucketLevel, scopeKey, seq, err)
	}
	return nil
}

// bucketLevelScopeKey builds the dedup scope_key for a LinesideBucketLevel:
// "<CoreNodeName>|<PayloadCode>|<State>", the key the Edge allocates the seq
// under (protocol.InvDeltaScopeBucketLevel). Stable: a rename on one side
// alone silently stops ordering the levels.
func bucketLevelScopeKey(coreNodeName, payloadCode string, state protocol.LinesideBucketState) string {
	return coreNodeName + "|" + payloadCode + "|" + string(state)
}

// InventoryInvariant is the plant-wide totals GET /api/inventory/invariant
// shows. BinSum is signed: bins go negative on overpack. BucketSum sums the
// active piles and stays non-negative by the schema's CHECK. Total is their
// sum, a trend indicator rather than an equation, since overpack, underpack
// and corrections move the bin sum either way (docs/uop-architecture.md,
// "The authoritative rows").
type InventoryInvariant struct {
	Total     int64
	BinSum    int64
	BucketSum int64
}

// SumInvariant returns the plant-wide running totals across all bins and the
// active lineside piles (a stranded row is a count anomaly, not stock); an
// empty table reads 0.
func (s *InventoryDeltaService) SumInvariant() (InventoryInvariant, error) {
	binSum, err := s.db.SumBinUOP()
	if err != nil {
		return InventoryInvariant{}, err
	}
	bucketSum, err := s.db.SumLinesideBuckets()
	if err != nil {
		return InventoryInvariant{}, err
	}
	return InventoryInvariant{
		Total:     binSum + bucketSum,
		BinSum:    binSum,
		BucketSum: bucketSum,
	}, nil
}
