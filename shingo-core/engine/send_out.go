package engine

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/service"
	"shingocore/store/bins"
	"shingocore/store/loaders"
)

// send_out.go: a person's taps on a bin at a loader's window, LOAD, CLEAR and
// PUSH, each one transaction with the bin's trip out of the window
// (dispatch.TapWindow), and the Clear of Core's own bins page, which makes none.

// WindowTap is a tap's bin as its door read it.
type WindowTap struct {
	Station string
	NodeID  int64
	Bin     *bins.Bin
	// CoreSends leaves the bin's trip out to Core. A station older than the
	// field files that move itself: for its LOAD and CLEAR Core ends no trip
	// and writes none.
	CoreSends bool
	// Pressed is the row of the station's log a CLEAR or a LOAD was pressed at
	// (service.Beside.Pressed); nil for none.
	Pressed *service.LogAnchor
	// Receives is the delivery the tap is the receipt of (dispatch.Dispatcher
	// .DeliveryAt), confirmed in its transaction; none for a station that sends its own.
	Receives dispatch.Delivery
	// Then runs last in the tap's transaction, on what the tap wrote and the trip
	// it left the bin; its error undoes the tap. Nil for nothing.
	Then func(*sql.Tx, dispatch.Trip, service.Written) error
}

// then is Then for a tap whose transaction has written w and trip.
func (tap WindowTap) then(tx *sql.Tx, trip dispatch.Trip, w service.Written) error {
	if tap.Then == nil {
		return nil
	}
	return tap.Then(tx, trip, w)
}

// LoadAtWindow is the bin.load ask's write: the LOAD (BinManifestService
// .LoadAtLine), or the one that replaces a tote (ReplaceAndBookDeparture), and
// with it, in its transaction, the bin's trip out and the window's hold. It
// returns the trip; what was written is tap.Then's.
//
// A window whose loader holds what it loads locks the bin until the operator's
// push or the dwell, so no finder and no robot takes it while the load is being
// finished. A window that cannot be read refuses the LOAD.
func (e *Engine) LoadAtWindow(tap WindowTap, manifestJSON, payloadCode string, declared *int64, replace bool) (dispatch.Trip, error) {
	window, err := e.db.LoaderWindowRules(tap.NodeID)
	if err != nil {
		return dispatch.Trip{}, err
	}
	holds := window != nil && window.Holds
	act := func(step tapStep) error {
		var trip dispatch.Trip
		beside := service.Beside{First: step.to(&trip), Pressed: tap.Pressed, Then: func(tx *sql.Tx, w service.Written) error {
			if holds {
				if err := bins.LockForHold(tx, tap.Bin.ID); err != nil {
					return err
				}
			}
			return tap.then(tx, trip, w)
		}}
		if replace {
			_, _, err := e.ReplaceAndBookDeparture(tap.Bin.ID, tap.NodeID, manifestJSON, payloadCode, declared, beside)
			return err
		}
		_, _, err := e.binManifest.LoadAtLine(tap.Bin.ID, manifestJSON, payloadCode, declared, beside)
		return err
	}
	if !tap.CoreSends {
		return dispatch.Trip{}, act(noTrip)
	}
	left, err := e.loadedBin(tap.Bin, payloadCode, declared, replace, holds)
	if err != nil {
		return dispatch.Trip{}, err
	}
	return e.tapWindow(dispatch.TapLoad, tap, window, left, act)
}

// tapStep is a tap's steps ahead of its own writes (dispatch.TapWindow): the trip
// they leave the bin, and the order issued for it.
type tapStep func(*sql.Tx) (dispatch.Trip, int64, error)

// noTrip is the step of a tap whose station files the bin's move itself.
func noTrip(*sql.Tx) (dispatch.Trip, int64, error) { return dispatch.Trip{}, 0, nil }

// to is step as service.Beside.First, its trip kept in trip for Beside.Then.
func (step tapStep) to(trip *dispatch.Trip) func(*sql.Tx) (int64, error) {
	return func(tx *sql.Tx) (issued int64, err error) {
		*trip, issued, err = step(tx)
		return issued, err
	}
}

// ClearAtWindow is the bin.clear ask's write (ClearForReuseStampAndBookDeparture)
// and, in its transaction, the emptied bin's trip out. A bin a robot is coming
// for is refused (dispatch.RefuseRobotComingTx). It returns the trip; what was
// written is tap.Then's.
func (e *Engine) ClearAtWindow(tap WindowTap, binTypeID *int64, stamp bins.BareStamp, layers *int) (dispatch.Trip, error) {
	act := func(step tapStep) error {
		var trip dispatch.Trip
		_, err := e.ClearForReuseStampAndBookDeparture(tap.Bin.ID, tap.NodeID, binTypeID, stamp, layers, service.Beside{First: step.to(&trip),
			Pressed: tap.Pressed, Then: func(tx *sql.Tx, w service.Written) error { return tap.then(tx, trip, w) }})
		return err
	}
	if !tap.CoreSends {
		return dispatch.Trip{}, act(func(tx *sql.Tx) (dispatch.Trip, int64, error) {
			return dispatch.Trip{}, 0, dispatch.RefuseRobotComingTx(tx, tap.Bin)
		})
	}
	window, err := e.db.LoaderWindowRules(tap.NodeID)
	if err != nil {
		return dispatch.Trip{}, err
	}
	left, err := e.clearedBin(tap.Bin, binTypeID, stamp, layers)
	if err != nil {
		return dispatch.Trip{}, err
	}
	return e.tapWindow(dispatch.TapClear, tap, window, left, act)
}

// PushAtWindow is the bin.push ask's write: the window's hold comes off the bin
// and its trip out goes, made now if it had none. Nothing else on the bin
// changes, and a trip that waits keeps its place. A person's lock stays, and the
// trip waits for it.
func (e *Engine) PushAtWindow(tap WindowTap) (dispatch.Trip, error) {
	window, err := e.db.LoaderWindowRules(tap.NodeID)
	if err != nil {
		return dispatch.Trip{}, err
	}
	left := *tap.Bin
	if left.OnHold() {
		left.Locked, left.LockedBy = false, ""
	}
	var released *bins.HoldRelease
	trip, err := e.tapWindow(dispatch.TapPush, tap, window, &left, func(step tapStep) error {
		tx, err := e.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
		trip, _, err := step(tx)
		if err != nil {
			return err
		}
		if released, err = bins.UnlockHold(tx, tap.Bin.ID); err != nil {
			return err
		}
		if err := tap.then(tx, trip, service.Written{}); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err == nil && released != nil {
		e.Events.Emit(HoldUnlockedEvent(*released, tap.Station))
	}
	return trip, err
}

// tapWindow runs act with the trip that cart, the bin as act will leave it, owes
// out of window (protocol.LoaderWindow.TripOut) in its transaction, and wakes
// the scanner that dispatches it. window is nil where no live loader has the
// node: the tap stands and the bin has no trip.
func (e *Engine) tapWindow(kind dispatch.Tap, tap WindowTap, window *loaders.WindowRules, cart *bins.Bin,
	act func(tapStep) error) (dispatch.Trip, error) {
	t := dispatch.WindowTap{Tap: kind, Station: tap.Station, NodeID: tap.NodeID, Cart: cart, None: protocol.NoTripNoLoader,
		Receives: tap.Receives}
	if window != nil {
		t.To, t.None = window.Trip.TripOut(protocol.WindowCart{Loaded: cart.PayloadCode != "", Bare: cart.BinTypeBare})
	}
	trip, err := e.dispatcher.TapWindow(t, func(step func(*sql.Tx) (dispatch.Trip, int64, error)) error { return act(step) })
	if trip.Order != "" && e.fulfillment != nil {
		e.fulfillment.Trigger()
	}
	return trip, err
}

// ClearOnPage is the bins page's Clear: a person says what a bin holds. It books
// no departure and sends no robot. At a loader's window it ends the trip that
// waited to take what the bin held, and makes none: PUSH at the station does. A
// trip a robot already has goes on, and one made while this Clear looked refuses
// it (dispatch.ErrCartChanged).
// PIN: TestWindowTrip_CoresClearEndsItAndMakesNone
func (e *Engine) ClearOnPage(b *bins.Bin) error {
	var (
		window *loaders.WindowRules
		ended  func()
		beside service.Beside
		err    error
	)
	if b.NodeID != nil {
		if window, err = e.db.LoaderWindowRules(*b.NodeID); err != nil {
			return err
		}
	}
	if window != nil {
		beside.First = func(tx *sql.Tx) (int64, error) {
			_, after, err := e.dispatcher.EndWaitingTripsTx(tx, *b.NodeID, b.ID, fmt.Sprintf("bin %s was cleared on Core's bins page", b.Label))
			var taken *dispatch.TripTakenError
			if errors.As(err, &taken) {
				return 0, nil
			}
			ended = after
			return 0, err
		}
	}
	if _, err := e.binManifest.ClearForReuseResolved(b.ID, func(*sql.Tx) (*int64, error) { return nil, nil },
		protocol.DeclaredByPerson, nil, beside); err != nil {
		return err
	}
	if ended != nil {
		ended()
	}
	return nil
}

// loadedBin is b as a LOAD of payloadCode leaves it: what a move's drop is
// chosen by, read before the LOAD's transaction. A bare cart takes its
// carrier's type (bins.StampCarrierForLoadTx).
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
	if holds && !b.Locked {
		left.Locked, left.LockedBy = true, "hold"
	}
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
