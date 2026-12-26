package engine

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol"

	"shingocore/material"
	"shingocore/service"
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
// BinManifestService.ClearForReuseResolved does. It is the unloader's door: the clear
// is the departure, so without it the storeroom climbs forever. One
// transaction because the clear destroys the quantities the rows derive from:
// rows written after it cannot be rebuilt, rows committed before it become a
// departure the plant never made if the clear fails. Not the bins page's Clear
// (ClearOnPage), the admin repair door, which books nothing.
// PIN: TestCMSClearEndToEnd_AFailedBookingRefusesTheClear
// PIN: TestCMSClearEndToEnd_TheServiceClearStaysSilent
func (e *Engine) ClearForReuseAndBookDeparture(binID, nodeID int64, binTypeID *int64) (int64, error) {
	return e.ClearForReuseStampAndBookDeparture(binID, nodeID, binTypeID, bins.StampNone, nil, service.Beside{})
}

// ClearForReuseStampAndBookDeparture is ClearForReuseAndBookDeparture with the
// two-stage stamp: under StampMarker or StampCarrier the type written is
// resolved inside the clear's own transaction (bins.ResolveBareStampTx) and
// binTypeID is ignored; under StampNone it is the explicit binTypeID.
//
// layers is the height a person declared with the CLEAR (BinClearRequest
// .Layers), nil when none was: written after the clear and the stamp, as layers
// × the cart's own totes per layer (BinManifestService.DeclareTotesTx). beside
// is what the caller commits with the clear; the departure is of the count it
// brings (Beside.Count), else of Core's.
func (e *Engine) ClearForReuseStampAndBookDeparture(binID, nodeID int64, binTypeID *int64, stamp bins.BareStamp, layers *int, beside service.Beside) (int64, error) {
	// No rows when nothing is owed to CMS: the node resolves to no boundary (an
	// untagged clear is invisible to CMS), the bin is drained or bare, or the
	// build failed, which buildClearDeparture has already counted and named.
	txns := e.buildClearDeparture(binID, nodeID, beside.Count.HeldNow())
	epoch, err := e.binManifest.ClearForReuseResolved(binID, func(tx *sql.Tx) (*int64, error) {
		if err := bookDepartureTx(tx, binID, txns, "clear"); err != nil {
			return nil, err
		}
		if stamp == bins.StampNone {
			return binTypeID, nil
		}
		return bins.ResolveBareStampTx(tx, binID, stamp)
	}, protocol.DeclaredByLifecycle, layers, beside)
	if err != nil {
		return 0, err
	}
	e.departureBooked(txns)
	e.notifyBinChanged(binID)
	return epoch, nil
}

// bookDepartureTx writes the rows act, a clear or a replace, owes CMS on act's
// transaction, before the count they were built from goes.
func bookDepartureTx(tx *sql.Tx, binID int64, txns []*cms.Transaction, act string) error {
	if len(txns) == 0 {
		return nil
	}
	if err := cms.CreateInTx(tx, txns); err != nil {
		return fmt.Errorf("book cms departure of bin %d: %w — the %s is REFUSED with it, "+
			"because clearing the bin destroys the counts these rows carry", binID, err, act)
	}
	return nil
}

// departureBooked announces the rows a committed act booked. After the commit:
// the event turns them into a posting, and one for rows a rollback removed
// would send CMS a departure that did not happen.
func (e *Engine) departureBooked(txns []*cms.Transaction) {
	if len(txns) > 0 {
		e.Events.Emit(Event{Type: EventCMSTransaction, Payload: CMSTransactionEvent{Transactions: txns}})
	}
}

// ReplaceAndBookDeparture is the LOAD that replaces a tote
// (BinManifestService.ReplaceAtLine) with the departure the old tote owes CMS
// booked in its transaction, as ClearForReuseStampAndBookDeparture books a
// CLEAR's: the old tote left the spot, so where the spot is a CMS boundary its
// count leaves the ledger. A departure whose rows cannot be written refuses
// the replace with them; a build that fails is counted and logged by
// buildClearDeparture and does not block it, as at the CLEAR. The event goes
// after the commit. beside is ReplaceAtLine's. Returns the final epoch and the
// count written.
func (e *Engine) ReplaceAndBookDeparture(binID, nodeID int64, manifestJSON, payloadCode string, declared *int64, beside service.Beside) (int64, int, error) {
	txns := e.buildClearDeparture(binID, nodeID, nil)
	epoch, uop, err := e.binManifest.ReplaceAtLine(binID, manifestJSON, payloadCode, declared, func(tx *sql.Tx) error {
		return bookDepartureTx(tx, binID, txns, "replace")
	}, beside)
	if err != nil {
		return 0, 0, err
	}
	e.departureBooked(txns)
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
// held is material.ClearEvent.Held.
func (e *Engine) buildClearDeparture(binID, nodeID int64, held *int) []*cms.Transaction {
	txns, uncounted, err := material.BuildClearTransactions(e.db, material.ClearEvent{
		BinID:  binID,
		NodeID: nodeID,
		Held:   held,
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
