package engine

import (
	"database/sql"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/store/bins"
)

// WindowTap is a LOAD's or a CLEAR's bin, as the door read it, and where the
// station's setup sends it from there; SendTo "" asks for no order.
type WindowTap struct {
	Station string
	NodeID  int64
	Bin     *bins.Bin
	SendTo  string
}

// LoadAtWindow is the bin.load ask's write: the LOAD (BinManifestService
// .LoadAtLine), or the one that replaces a tote (ReplaceAndBookDeparture), and
// with it, in its transaction, the window's hold and the move that takes the
// bin to tap.SendTo. It returns the LOAD's epoch and count and that move's
// uuid (dispatch.SendOutWith).
//
// A window whose loader holds what it loads locks the bin until the operator's
// push or the dwell, so no finder and no robot takes it while the load is being
// finished. A failed read of the window holds nothing and makes no order: the
// load is the fact, and the station files the move as it would without an answer.
func (e *Engine) LoadAtWindow(tap WindowTap, manifestJSON, payloadCode string, declared *int64, replace bool) (epoch int64, uop int, sent string, err error) {
	window, err := e.db.LoaderWindowRules(tap.NodeID)
	if err != nil {
		e.logFn("engine: load of bin %d: %v: it is not held and Core orders no move for it", tap.Bin.ID, err)
		tap.SendTo = ""
	}
	sent, err = e.tapAndSend(tap, window.TakesBare,
		func() (*bins.Bin, error) { return e.loadedBin(tap.Bin, payloadCode, declared, replace, window.Holds) },
		func(then func(*sql.Tx) error) (err error) {
			hold := func(tx *sql.Tx) error {
				if window.Holds {
					if err := bins.LockForHold(tx, tap.Bin.ID); err != nil {
						return err
					}
				}
				if then == nil {
					return nil
				}
				return then(tx)
			}
			if replace {
				epoch, uop, err = e.ReplaceAndBookDeparture(tap.Bin.ID, tap.NodeID, manifestJSON, payloadCode, declared, hold)
			} else {
				epoch, uop, err = e.binManifest.LoadAtLine(tap.Bin.ID, manifestJSON, payloadCode, declared, hold)
			}
			return err
		})
	return epoch, uop, sent, err
}

// ClearAtWindow is the bin.clear ask's write (ClearForReuseStampAndBookDeparture)
// and, in its transaction, the move that takes the emptied bin to tap.SendTo.
// It returns the CLEAR's epoch and that move's uuid (dispatch.SendOutWith).
func (e *Engine) ClearAtWindow(tap WindowTap, binTypeID *int64, stamp bins.BareStamp, layers *int) (epoch int64, sent string, err error) {
	sent, err = e.tapAndSend(tap, true,
		func() (*bins.Bin, error) { return e.clearedBin(tap.Bin, binTypeID, stamp, layers) },
		func(then func(*sql.Tx) error) (err error) {
			epoch, err = e.ClearForReuseStampAndBookDeparture(tap.Bin.ID, tap.NodeID, binTypeID, stamp, layers, then)
			return err
		})
	return epoch, sent, err
}

// tapAndSend runs act, with the move to tap.SendTo in its transaction when the
// tap asks for one, and wakes the scanner that dispatches it. as is the bin as
// act will leave it; one that cannot be told leaves the move to the station.
func (e *Engine) tapAndSend(tap WindowTap, names bool, as func() (*bins.Bin, error), act func(then func(*sql.Tx) error) error) (string, error) {
	if tap.SendTo == "" {
		return "", act(nil)
	}
	left, err := as()
	if err != nil {
		e.logFn("engine: no move ordered for bin %d at %s: %v", tap.Bin.ID, tap.Bin.NodeName, err)
		return "", act(nil)
	}
	sent, err := e.dispatcher.SendOutWith(dispatch.SendOut{Station: tap.Station, Window: tap.Bin.NodeName,
		To: tap.SendTo, Bin: left, Names: names}, act)
	if sent != "" && e.fulfillment != nil {
		e.fulfillment.Trigger()
	}
	return sent, err
}

// loadedBin is b as a LOAD of payloadCode leaves it: what a move's drop is
// chosen by, read before the LOAD's transaction. A bare cart takes its
// carrier's type (StampCarrierForLoad).
// PIN: TestWindowTap_TheMoveIsPlannedOnTheBinAsWritten
func (e *Engine) loadedBin(b *bins.Bin, payloadCode string, declared *int64, replace, holds bool) (*bins.Bin, error) {
	uop, _, err := e.binManifest.LineLoad(b.ID, payloadCode, declared)
	if err != nil {
		return nil, err
	}
	part, err := e.db.GetPayloadByCode(payloadCode)
	if err != nil {
		return nil, err
	}
	left := *b
	if err := e.asCarrier(&left); err != nil {
		return nil, err
	}
	if replace {
		left.TotesOnCart = nil
	}
	left.PayloadCode, left.UOPRemaining, left.UOPCapacity, left.ManifestConfirmed = payloadCode, uop, part.UOPCapacity, true
	left.Locked = b.Locked || holds
	return &left, nil
}

// clearedBin is b as a CLEAR leaves it, loadedBin's twin: of binTypeID, or of
// the type its stamp gives it, holding nothing, with the totes its declared
// layers make and no hold. A person's lock stays.
func (e *Engine) clearedBin(b *bins.Bin, binTypeID *int64, stamp bins.BareStamp, layers *int) (*bins.Bin, error) {
	left := *b
	switch {
	case stamp == bins.StampMarker:
		id, err := bins.EnsureBareMarker(e.db.DB, b.BinTypeID)
		if err != nil {
			return nil, err
		}
		if err := e.asType(&left, id); err != nil {
			return nil, err
		}
	case stamp == bins.StampCarrier:
		if err := e.asCarrier(&left); err != nil {
			return nil, err
		}
	case binTypeID != nil:
		if err := e.asType(&left, *binTypeID); err != nil {
			return nil, err
		}
	}
	left.PayloadCode, left.UOPRemaining, left.UOPCapacity, left.ManifestConfirmed, left.TotesOnCart = "", 0, 0, false, nil
	if layers != nil && protocol.IsToteType(left.TotesPerLayer) {
		totes := *layers * *left.TotesPerLayer
		left.TotesOnCart = &totes
	}
	if b.OnHold() {
		left.Locked, left.LockedBy = false, ""
	}
	return &left, nil
}

// asCarrier gives a bare cart its carrier's type and leaves any other bin.
func (e *Engine) asCarrier(b *bins.Bin) error {
	if !b.BinTypeBare {
		return nil
	}
	marker, err := e.db.GetBinType(b.BinTypeID)
	if err != nil || marker.BareOf == nil {
		return err
	}
	return e.asType(b, *marker.BareOf)
}

// asType gives b the type id names.
func (e *Engine) asType(b *bins.Bin, id int64) error {
	t, err := e.db.GetBinType(id)
	if err != nil {
		return err
	}
	b.BinTypeID, b.BinTypeCode, b.BinTypeBare, b.TotesPerLayer = t.ID, t.Code, t.Bare, t.TotesPerLayer
	return nil
}
