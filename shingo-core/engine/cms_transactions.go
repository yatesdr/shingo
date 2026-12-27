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
// ClearAtWindow, a person's CLEAR, and a home's clear (issueClear), by
// ClearForReuseStampAndBookDeparture; LoadAtWindow's LOAD that replaces a tote,
// by ReplaceAndBookDeparture. There is no Engine wrapper for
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
// rows it could not write cannot be rebuilt, rows committed before it become a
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
// is what the caller commits with the clear, after its departure (departing).
func (e *Engine) ClearForReuseStampAndBookDeparture(binID, nodeID int64, binTypeID *int64, stamp bins.BareStamp, layers *int, beside service.Beside) (int64, error) {
	beside, booked := e.departing(binID, nodeID, "clear", beside)
	epoch, err := e.binManifest.ClearForReuseResolved(binID, func(tx *sql.Tx) (*int64, error) {
		if stamp == bins.StampNone {
			return binTypeID, nil
		}
		return bins.ResolveBareStampTx(tx, binID, stamp)
	}, protocol.DeclaredByLifecycle, layers, beside)
	if err != nil {
		return 0, err
	}
	booked()
	e.notifyBinChanged(binID)
	return epoch, nil
}

// departing is beside for act, a clear or a replace of bin binID at node nodeID,
// with what the bin's old contents owe CMS there booked on act's transaction, at
// the count act took (service.Written.Gone), before beside.Then. What the bin held is
// read here, since act destroys it. booked is for after the commit: its event
// turns the rows into a posting, and one for rows a rollback removed would send
// CMS a departure that did not happen.
func (e *Engine) departing(binID, nodeID int64, act string, beside service.Beside) (with service.Beside, booked func()) {
	var txns []*cms.Transaction
	left, then := e.readDeparture(binID, nodeID), beside.Then
	beside.Then = func(tx *sql.Tx, w service.Written) error {
		if txns = e.departureRows(binID, left, w.Gone); len(txns) > 0 {
			if err := cms.CreateInTx(tx, txns); err != nil {
				return fmt.Errorf("book cms departure of bin %d: %w — the %s is REFUSED with it, "+
					"because clearing the bin destroys the counts these rows carry", binID, err, act)
			}
		}
		if then == nil {
			return nil
		}
		return then(tx, w)
	}
	return beside, func() {
		if len(txns) > 0 {
			e.Events.Emit(Event{Type: EventCMSTransaction, Payload: CMSTransactionEvent{Transactions: txns}})
		}
	}
}

// ReplaceAndBookDeparture is the LOAD that replaces a tote
// (BinManifestService.ReplaceAtLine) with the departure the old tote owes CMS
// booked in its transaction, as a CLEAR's is (departing): the old tote left the
// spot, so where the spot is a CMS boundary its count leaves the ledger. beside
// is ReplaceAtLine's. Returns the final epoch and the count written.
func (e *Engine) ReplaceAndBookDeparture(binID, nodeID int64, manifestJSON, payloadCode string, declared *int64, beside service.Beside) (int64, int, error) {
	beside, booked := e.departing(binID, nodeID, "replace", beside)
	epoch, uop, err := e.binManifest.ReplaceAtLine(binID, manifestJSON, payloadCode, declared, beside)
	if err != nil {
		return 0, 0, err
	}
	booked()
	return epoch, uop, nil
}

// readDeparture is what a clear at a node owes CMS (material.ReadDeparture), and
// with departureRows the loud half: they refuse nothing, and count and name
// everything they drop. A build failure (an unparseable manifest, a template
// line naming no part, a cycle in the node tree) does not block the clear, or
// the bin would become permanently unclearable: a broken inventory feed must not
// brake the plant. The loss is counted into cmsBuildFailures, which ranks first
// on the health verdict, and the log line names the payload and uop_remaining
// while the clear is about to destroy them.
func (e *Engine) readDeparture(binID, nodeID int64) *material.Departure {
	left, err := material.ReadDeparture(e.db, binID, nodeID)
	if err != nil {
		e.cmsBuildFailures.Add(1)
		e.logFn("engine: cms clear build for bin %d at node %d: %v — "+
			"this departure will NOT reach the CMS ledger, and the clear DESTROYS "+
			"what it would have been counted from (%s)",
			binID, nodeID, err, e.binContentsForLog(binID))
	}
	return left
}

// departureRows is the rows of left for a clear that took gone from the bin.
func (e *Engine) departureRows(binID int64, left *material.Departure, gone int) []*cms.Transaction {
	txns, uncounted := left.Rows(gone)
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
