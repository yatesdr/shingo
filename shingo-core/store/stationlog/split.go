package stationlog

import (
	"database/sql"
	"fmt"
)

// split.go: a catch-up's lump split between the bin at its seat when its stop
// began and the bin the judging charges (splitOf), and the record of the parts
// the first took as used (Absorption).

// split is how a catch-up's lump of L parts splits. bin is the seat's cart
// when its stop began (the draw's cart_before; 0 for no split). release is
// the row of bin's end the count n was read from (endOf; 0 for none, where n
// is c, the draw's count_before). absorbed is what bin's record lost inside
// the stretch, c − n signed by the role as the count moves (signOf), clamped
// to 0 and L. cleared: that end declared 0 or below, which clears the bin.
type split struct {
	bin      int64
	release  int64
	absorbed int
	cleared  bool
}

// splitOf is d's split: none for a row that is not a catch-up draw carrying
// its seat's cart and count at its stop (cart_before, count_before) and its
// told stamp before it. n is the count of that cart's end the split reads
// (endOf); with none n is c, so nothing is absorbed. A release before the
// stop left the seat's count at n, so c − n is 0 for it (the Edge's
// TestRelease_TheSeatReadsTheReleasedCount). One statement where it reads.
// PIN: TestCatchUp_TheNewBinIsChargedTheLumpLessWhatTheOldBinLost
// PIN: TestSplit_AMaterialPageReleaseIsTheOldBinsEnd
func splitOf(tx *sql.Tx, station string, era int64, d pendingDraw) (split, error) {
	f := d.facts
	if d.kind != KindDraw || !f.CatchUp || f.ToldBefore == nil || d.cartBefore == 0 || d.countBefore == nil ||
		d.in.Parts <= 0 {
		return split{}, nil
	}
	s := split{bin: d.cartBefore}
	row, n, err := endOf(tx, station, era, d.id, d.node, d.seat, d.cartBefore, *f.ToldBefore)
	if err != nil || row == 0 {
		return s, err
	}
	lost := int(signOf(d.role)) * (n - *d.countBefore)
	s.release, s.absorbed, s.cleared = row, min(max(lost, 0), d.in.Parts), n <= 0
	return s, nil
}

// endOf is the row and count of cart's end in the stay the stop began in: the
// latest of its RELEASE rows at node and its person's counts at seat (a
// Material page release: personsCount) in station's era below row id and
// above the told row that told the seat stamp toldBefore. 0 for none, and
// where the log holds no such told row. The station writes that row after Core
// placed the cart, so the read starts at the row Core had applied as it did; at
// the era's first where Core's placement names no row of the era. One
// statement.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func endOf(q querier, station string, era, id int64, node string, seat, cart, toldBefore int64) (int64, int, error) {
	rows, err := q.Query(`WITH placed AS (SELECT COALESCE((SELECT p.to_applied FROM bin_placements p
		       WHERE p.seq = $8 AND p.to_station_uid = $1 AND p.to_era = $2), 0) AS after)
		SELECT r.id, r.kind, r.body, (r.body->>'count')::numeric::int FROM station_log r
		WHERE r.station_uid = $1 AND r.era = $2 AND r.id > (SELECT after FROM placed) AND r.id < $4
		  AND (r.kind = $3 AND r.body->>'node' = $5
		       OR r.kind = $9 AND jsonb_typeof(r.body->'seat') = 'number' AND (r.body->>'seat')::numeric = $10)
		  AND jsonb_typeof(r.body->'cart') = 'number' AND (r.body->>'cart')::numeric = $6
		  AND jsonb_typeof(r.body->'count') = 'number'
		  AND r.id > (SELECT max(t.id) FROM station_log t
		       WHERE t.station_uid = $1 AND t.era = $2 AND t.kind = $7 AND t.id > (SELECT after FROM placed) AND t.id < $4
		         AND t.body->>'node' = $5 AND jsonb_typeof(t.body->'stamp') = 'number' AND (t.body->>'stamp')::numeric = $8)
		ORDER BY r.id DESC`, station, era, KindRelease, id, node, cart, KindTold, toldBefore, KindCount, seat)
	if err != nil {
		return 0, 0, fmt.Errorf("read the end of cart %d before row %d: %w", cart, id, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r Row
			n int
		)
		if err := rows.Scan(&r.ID, &r.Kind, &r.Body, &n); err != nil {
			return 0, 0, fmt.Errorf("read the end of cart %d before row %d: %w", cart, id, err)
		}
		// A count row that does not read ends no stay; its page set it aside.
		if _, ok, _ := personsCount(station, era, r); r.Kind == KindRelease || ok {
			return r.ID, n, nil
		}
	}
	return 0, 0, rows.Err()
}

// onSeat reports whether the split applies to v standing on the seat's cart
// (row 3): the cart the stop began with, still the seat's, charged by the
// draw. A release inside the stretch then took the absorbed parts off it
// already, so the draw is charged the rest (judgeOne), and flagged where that
// release cleared it.
// PIN: TestCatchUp_AReleaseInsideTheStretchIsNotTakenOffTwice
func (s split) onSeat(d pendingDraw, v Verdict) bool {
	effect, _ := effectOf(d.out)
	return s.absorbed > 0 && v.Row == 3 && v.Stands && d.facts.Cart == s.bin && effect == EffectCart
}

// Absorption is the parts a catch-up's split took as used from the bin at its
// seat when its stop began: the catch-up's row (Station, Era, ID) at Node, the
// bin, the parts, the row of the bin's end whose count the split read (endOf),
// and where the rest of the lump went: Rest parts charged to ChargedTo, or on
// no bin where ChargedTo is 0 (judgeOne).
type Absorption struct {
	Station   string
	Era, ID   int64
	Node      string
	Bin       int64
	Parts     int
	Release   int64
	ChargedTo int64
	Rest      int
}

// AbsorptionRecorder records a in the page's transaction: its ledger row,
// which this package cannot write (store/audit imports it).
type AbsorptionRecorder func(tx *sql.Tx, a Absorption) error
