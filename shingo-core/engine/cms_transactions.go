package engine

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol"

	"shingocore/material"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/cms"
)

// cms_transactions.go: thin engine wrappers around shingocore/material, whose
// boundary walk and transaction builders are pure. This file persists what they
// return (e.db.CreateCMSTransactions) and emits EventCMSTransaction. Callers:
// wiring.go's CMS transaction logging subscription (RecordMovementTransactions);
// www/handlers_telemetry.go's binClear, the bin.clear ask
// (ClearForReuseStampAndBookDeparture); its binLoad with expect=replace
// (ReplaceAndBookDeparture). There is no Engine wrapper for
// material.FindCMSBoundary: one that turned a store error into "no boundary"
// emitted zero transactions on a transient failure. Call it and handle the error.

// RecordMovementTransactions logs CMS transactions when a bin moves
// between different CMS boundaries. The build itself is pure; this
// wrapper handles persistence and event emission.
func (e *Engine) RecordMovementTransactions(ev BinUpdatedEvent) {
	// A replay re-emits a move the ledger already booked. Emitting a second
	// source-decrement / dest-increment pair for it is a phantom transfer at
	// the plant's inventory boundary, not a duplicate audit row.
	if ev.Replay {
		return
	}
	txns, uncounted, err := material.BuildMovementTransactions(e.db, material.MovementEvent{
		BinID:      ev.BinID,
		FromNodeID: ev.FromNodeID,
		ToNodeID:   ev.ToNodeID,
		RobotID:    ev.RobotID,
		OrderID:    ev.OrderID,
	})
	if err != nil {
		// COUNTED, not just logged. This drops a real physical move off the
		// CMS ledger and leaves no row anywhere — no transaction, therefore no
		// posting — so every count on the health page would report a plant that
		// simply did not move anything. The counter is the only trace.
		e.cmsBuildFailures.Add(1)
		e.logFn("engine: cms movement build for bin %d (%d -> %d): %v — "+
			"this move will NOT reach the CMS ledger",
			ev.BinID, ev.FromNodeID, ev.ToNodeID, err)
		return
	}
	if uncounted != nil {
		// The same loss by a third door: the build succeeded, but parts with no
		// ratio to count them by are booked nowhere (a manifest naming payload
		// codes where the template keys on part numbers). A bin loaded before the
		// identity correction (v108) stays uncountable until it next cycles, and
		// this count makes that window a number on the health page.
		e.cmsBuildFailures.Add(1)
		e.logFn("engine: cms movement for bin %d (payload %q): the template counts none of "+
			"%s — %s NOT reach the CMS ledger. A manifest line has to name a part the "+
			"payload's template lists; a bin loaded before the identity correction names "+
			"what the template used to say, and is counted again on its next load.",
			ev.BinID, uncounted.PayloadCode, strings.Join(uncounted.CatIDs, ", "),
			pluralWill(len(uncounted.CatIDs)))
	}
	if len(txns) == 0 {
		return
	}
	if err := e.db.CreateCMSTransactions(txns); err != nil {
		// Same loss by a different door: the rows were built and could not be
		// stored, so nothing downstream will ever see them either.
		e.cmsBuildFailures.Add(1)
		e.logFn("engine: cms transactions for bin %d: %v — "+
			"%d rows will NOT reach the CMS ledger", ev.BinID, err, len(txns))
		return
	}
	e.Events.Emit(Event{Type: EventCMSTransaction, Payload: CMSTransactionEvent{Transactions: txns}})
}

// ClearForReuseAndBookDeparture clears a bin's manifest and, when its node
// resolves to a CMS boundary, books the departure of its contents in the same
// database transaction; it returns the new delta_epoch, as
// BinManifestService.ClearForReuse does. It is the unloader's door: the clear
// is the departure, so without it the storeroom climbs forever. One
// transaction because the clear destroys the quantities the rows derive from:
// rows written after it cannot be rebuilt, rows committed before it become a
// departure the plant never made if the clear fails. Not the UI's binClear
// (www/bin_actions.go), the admin repair door, which books nothing.
// PIN: TestCMSClearEndToEnd_AFailedBookingRefusesTheClear
// PIN: TestCMSClearEndToEnd_TheServiceClearStaysSilent
func (e *Engine) ClearForReuseAndBookDeparture(binID, nodeID int64, binTypeID *int64) (int64, error) {
	return e.ClearForReuseStampAndBookDeparture(binID, nodeID, binTypeID, bins.StampNone, nil)
}

// ClearForReuseStampAndBookDeparture is ClearForReuseAndBookDeparture with the
// two-stage stamp: under StampMarker or StampCarrier the type written is
// resolved inside the clear's own transaction (bins.ResolveBareStampTx) and
// binTypeID is ignored; under StampNone it is the explicit binTypeID, exactly
// as before.
//
// layers is the height a person declared with the CLEAR (BinClearRequest
// .Layers), nil when none was. It is written after the clear and the stamp, in
// the same transaction, as layers × the cart's own totes per layer
// (BinManifestService.DeclareTotesTx). nil adds no statement.
func (e *Engine) ClearForReuseStampAndBookDeparture(binID, nodeID int64, binTypeID *int64, stamp bins.BareStamp, layers *int) (int64, error) {
	resolve := func(tx *sql.Tx) (*int64, error) {
		if stamp == bins.StampNone {
			return binTypeID, nil
		}
		return bins.ResolveBareStampTx(tx, binID, stamp)
	}
	txns := e.buildClearDeparture(binID, nodeID)
	if len(txns) == 0 {
		// Nothing is owed to CMS, so the clear owns its own transaction: the
		// node resolves to no boundary (an untagged clear is invisible to CMS),
		// the bin is drained or bare, or the build failed, which
		// buildClearDeparture has already counted and named.
		epoch, err := e.binManifest.ClearForReuseResolved(binID, resolve, protocol.DeclaredByLifecycle, layers)
		if err == nil {
			e.notifyBinChanged(binID)
		}
		return epoch, err
	}

	tx, err := e.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin clear-and-book tx for bin %d: %w", binID, err)
	}
	defer tx.Rollback()
	// The clear declares a count: the stations it anchors at are locked before
	// resolve or the clear holds the bin, the house order (audit.LockAnchorsTx).
	// PIN: TestDeclaration_EveryClearWaitsForTheStationBeforeItHoldsTheCart
	if err := audit.LockAnchorsTx(tx, binID); err != nil {
		return 0, err
	}
	if err := cms.CreateInTx(tx, txns); err != nil {
		return 0, fmt.Errorf("book cms departure of bin %d: %w — the clear is REFUSED with it, "+
			"because clearing the bin destroys the counts these rows carry", binID, err)
	}
	stamped, err := resolve(tx)
	if err != nil {
		return 0, err
	}
	epoch, err := e.binManifest.ClearForReuseTx(tx, binID, stamped, audit.OpClearForReuse,
		"engine/cms_transactions.go:ClearForReuseAndBookDeparture", protocol.DeclaredByLifecycle)
	if err != nil {
		return 0, err
	}
	if layers != nil {
		if err := e.binManifest.DeclareTotesTx(tx, binID, *layers,
			"engine/cms_transactions.go:ClearForReuseAndBookDeparture"); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit clear-and-book for bin %d: %w", binID, err)
	}

	// AFTER THE COMMIT, never before. The event is what turns these rows into a
	// posting, and a posting for rows a rollback removed would send CMS a
	// departure that did not happen.
	e.Events.Emit(Event{Type: EventCMSTransaction, Payload: CMSTransactionEvent{Transactions: txns}})
	e.notifyBinChanged(binID)
	return epoch, nil
}

// ReplaceAndBookDeparture is the LOAD that replaces a tote
// (BinManifestService.ReplaceAtLine) with the departure the old tote owes CMS
// booked in its transaction, as ClearForReuseStampAndBookDeparture books a
// CLEAR's: the old tote left the spot, so where the spot is a CMS boundary its
// count leaves the ledger. A departure whose rows cannot be written refuses
// the replace with them; a build that fails is counted and logged by
// buildClearDeparture and does not block it, as at the CLEAR. The event goes
// after the commit. Returns the final epoch and the count written.
func (e *Engine) ReplaceAndBookDeparture(binID, nodeID int64, manifestJSON, payloadCode string, declared *int64) (int64, int, error) {
	txns := e.buildClearDeparture(binID, nodeID)
	var book func(*sql.Tx) error
	if len(txns) > 0 {
		book = func(tx *sql.Tx) error {
			if err := cms.CreateInTx(tx, txns); err != nil {
				return fmt.Errorf("book cms departure of bin %d: %w — the replace is REFUSED with it, "+
					"because clearing the bin destroys the counts these rows carry", binID, err)
			}
			return nil
		}
	}
	epoch, uop, err := e.binManifest.ReplaceAtLine(binID, manifestJSON, payloadCode, declared, book)
	if err != nil {
		return 0, 0, err
	}
	if len(txns) > 0 {
		e.Events.Emit(Event{Type: EventCMSTransaction, Payload: CMSTransactionEvent{Transactions: txns}})
	}
	return epoch, uop, nil
}

// buildClearDeparture returns the rows a clear owes CMS, and is the loud half:
// it refuses nothing, and counts and names everything it drops. A build
// failure (an unparseable manifest, a template line naming no part, a cycle
// in the node tree) does not block the clear, or the bin would become
// permanently unclearable and the operator's repair path would go: a broken
// inventory feed must not brake the plant. The loss is counted into
// cmsBuildFailures, which ranks first on the health verdict, and the log line
// names the payload and uop_remaining while the clear is about to destroy them.
func (e *Engine) buildClearDeparture(binID, nodeID int64) []*cms.Transaction {
	txns, uncounted, err := material.BuildClearTransactions(e.db, material.ClearEvent{
		BinID:  binID,
		NodeID: nodeID,
	})
	if err != nil {
		e.cmsBuildFailures.Add(1)
		e.logFn("engine: cms clear build for bin %d at node %d: %v — "+
			"this departure will NOT reach the CMS ledger, and the clear DESTROYS "+
			"what it would have been counted from (%s)",
			binID, nodeID, err, e.binContentsForLog(binID))
		return nil
	}
	if uncounted != nil {
		// The same loss by the quietest door: parts with no ratio are booked
		// nowhere. A manifest line must name a part the template lists, and a
		// clear ends the bin's load, so there is no next load to count it on.
		e.cmsBuildFailures.Add(1)
		e.logFn("engine: cms clear for bin %d (payload %q): the template counts none of "+
			"%s — %s NOT reach the CMS ledger. The clear destroys the count, so this "+
			"one does not come back on the bin's next load.",
			binID, uncounted.PayloadCode, strings.Join(uncounted.CatIDs, ", "),
			pluralWill(len(uncounted.CatIDs)))
	}
	return txns
}

// binContentsForLog names what a bin holds, for a failure line written while the
// contents still exist. Best-effort by design: the caller is already on an error
// path, and a second failure here must not replace the first one's message.
func (e *Engine) binContentsForLog(binID int64) string {
	bin, err := e.db.GetBin(binID)
	if err != nil || bin == nil {
		return "bin contents unreadable"
	}
	manifest := ""
	if bin.Manifest != nil {
		manifest = *bin.Manifest
	}
	return fmt.Sprintf("payload=%q uop_remaining=%d manifest=%s", bin.PayloadCode, bin.UOPRemaining, manifest)
}

// pluralWill agrees the verb with the number of uncounted parts, so the log
// line reads as a sentence in both the one-part and many-part cases.
func pluralWill(n int) string {
	if n == 1 {
		return "that part will"
	}
	return "those parts will"
}
