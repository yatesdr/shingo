package store

// Delegate file: inventory listing lives in store/inventory/.
// This file preserves the *store.DB method surface so external callers
// don't need to change.

import (
	"database/sql"
	"time"

	"shingocore/store/audit"
	"shingocore/store/inventory"
	"shingocore/store/orders"
	"shingocore/store/sourceability"
	"shingocore/store/stationlog"
)

func (db *DB) ListInventory() ([]inventory.Row, error) {
	return inventory.List(db.DB)
}

// ListLinesideBuckets returns every authoritative lineside_buckets row
// joined to the node hierarchy. Surfaces the bucket data the
// /api/buckets endpoint and the Core Bins page render against.
func (db *DB) ListLinesideBuckets() ([]inventory.BucketRow, error) {
	return inventory.ListLinesideBuckets(db.DB)
}

// LoopBindings lists every monitored binding with its cycles completed between
// start and end (inventory.LoopBindings): the first of the /inventory page's
// Loop reads, which service/inventory_loop.go lists.
func (db *DB) LoopBindings(start, end time.Time) ([]inventory.Binding, error) {
	return inventory.LoopBindings(db.DB, start, end)
}

// LoopBins lists the bins in the loop; outOfLoop is the in-loop sum's own predicate.
func (db *DB) LoopBins(outOfLoop string) ([]inventory.LoopBin, error) {
	return inventory.LoopBins(db.DB, outOfLoop)
}

// LoopClaims lists the running styles' claims.
func (db *DB) LoopClaims() ([]inventory.LoopClaim, error) {
	return inventory.LoopClaims(db.DB)
}

// LoopNodeRates reads sourceability's node rates over rateWindow, for the
// Lines table's time left.
func (db *DB) LoopNodeRates(rateWindow time.Duration) (sourceability.NodeRates, error) {
	return sourceability.ReadNodeRates(db.DB, rateWindow)
}

// LoopLiveOrders lists the live orders not yet delivered, for the Lines
// table's On the way.
func (db *DB) LoopLiveOrders() ([]inventory.LiveOrder, error) {
	return inventory.LoopLiveOrders(db.DB)
}

// LoopNoCart reads, for each seat's node, the parts its station logged there
// with no cart since Core's last cart word (stationlog.NoCartSince), for the
// Lines table.
func (db *DB) LoopNoCart(seats []stationlog.Seat) (map[string]int, error) {
	return stationlog.NoCartSince(db.DB, seats)
}

// LoopFolds folds every bin's count at once, and names the bins whose stored
// count is not their fold (stationlog.FoldBins), for the doubt line's marks,
// its parts not placed and its two counts that differ. One snapshot: a bin
// part-way through a page's apply is read before it or after it.
// PIN: TestLoopFolds_ABinPartWayThroughAPageIsNotNamed (service)
func (db *DB) LoopFolds() (folds map[int64]stationlog.Folded, apart []stationlog.CountApart, err error) {
	err = ReadSnapshot(db.DB, func(tx *sql.Tx) error {
		folds, apart, err = stationlog.FoldBins(tx)
		return err
	})
	return folds, apart, err
}

// LoopSeatDisagreements reads the seats whose station holds a cart Core does
// not hold there, or none where Core holds one
// (stationlog.OpenSeatDisagreements), for the doubt line.
func (db *DB) LoopSeatDisagreements() ([]stationlog.SeatDisagreement, error) {
	return stationlog.OpenSeatDisagreements(db.DB)
}

// LoopSeatParts reads the parts stations charged another cart at the seats
// where Core held a bin, by that bin (stationlog.SeatParts), for the doubt
// line's parts not placed.
func (db *DB) LoopSeatParts() (map[int64]int, error) {
	return stationlog.SeatParts(db.DB)
}

// LoopRestored reads the bins an era close of a station's log touched that no
// person has counted since (stationlog.RestoredBins; a person's count is a
// cycle count, audit.OpCycleCount, which only BinService's count doors write),
// for the doubt line.
func (db *DB) LoopRestored() ([]stationlog.RestoredBin, error) {
	return stationlog.RestoredBins(db.DB, audit.OpCycleCount)
}

// LoopCatchUps reads the bins the station logs' catch-ups left in doubt
// (stationlog.CatchUpBins), for the doubt line. A person confirms a bin by a
// release at 0 (empty, or under its count), a count made at Core or at the
// station's count door (cycle_count), or a release whose count the person
// typed in place of the station's own: Core writes an override row when the
// release's Count differs from its CountSuggested
// (BinManifestService.AuditReleaseOverride).
func (db *DB) LoopCatchUps() ([]stationlog.CatchUpBin, error) {
	return stationlog.CatchUpBins(db.DB, stationlog.Confirmers{
		Ops: []string{audit.OpReleasedEmpty, audit.OpReleasedEmptyFallback, audit.OpReleasedUnderpack,
			audit.OpCycleCount, audit.OpCycleCountOverCapacity},
		Typed:    []string{audit.OpReleasedPartial, audit.OpReleasedPartialFallback},
		Override: audit.OpOperatorOverrideReleasePartial,
	})
}

// LeadTimesByPayload is the calculator's input read for every payload at once.
func (db *DB) LeadTimesByPayload(r orders.LeadTimeRange) (map[string]orders.LeadTimeInputs, error) {
	return orders.LeadTimesByPayload(db.DB, r)
}

// PayloadCountHolders lists the bins and active piles of a payload whose count
// is not 0, at most limit of each, with the totals (inventory.CountHolders), for
// the payload guards in service.PayloadService.
func (db *DB) PayloadCountHolders(code string, limit int) ([]inventory.Holder, int, int, error) {
	return inventory.CountHolders(db.DB, code, limit)
}
