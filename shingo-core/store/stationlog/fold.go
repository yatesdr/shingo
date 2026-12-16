package stationlog

import (
	"database/sql"
	"encoding/json"
	"fmt"
)

// fold.go: a cart's count from its parts. Fold is the latest count declared
// for the cart (bin_declarations) plus the parts of every verdict after it
// that moves the cart (station_log_verdicts: standing and charged-to rows)
// among the rows that count (CountsSQL): a row of an era Core closed counts
// on both sides of the close, as Core counted it, and a first count since a
// close is flagged, so moves no cart. Computed beside the live count, not in
// its place. It also counts the parts the flagged rows after the declaration
// charged the cart on the Edge (Folded.Flagged), for /inventory's doubt line;
// a catch-up's (RowCatchUp) is not among them: CatchUpBins names its bins.
// PIN: TestFold_ACountAtCoreMidStayKeepsTheStrokesAfterIt
// PIN: TestFold_AClosedErasRowsFoldAsCoreCountedThem
// PIN: TestFold_StrictAfterAReplacementCapsTheCharge

// Declaration is a count declared for a cart: its count and op, and its
// anchor (Station "" for none; Edge for a row the Edge named), with the
// cart's latest placement stamp as it was made.
type Declaration struct {
	ID      int64
	Count   int
	Op      string
	Station string
	Era     int64
	Anchor  int64
	Edge    bool
	Stamp   int64
}

// laterThan reports whether d is a later declaration than o: a later stay
// first, then at one station its later row, then the later write.
func (d Declaration) laterThan(o Declaration) bool {
	switch {
	case d.Stamp != o.Stamp:
		return d.Stamp > o.Stamp
	case d.Station != "" && d.Station == o.Station && (d.Era != o.Era || d.Anchor != o.Anchor):
		return d.Era > o.Era || (d.Era == o.Era && d.Anchor > o.Anchor)
	}
	return d.ID > o.ID
}

// Folded is a cart's folded count: the declaration it starts from (Declared
// false for none: it starts from 0) and the verdicts it added. Flagged is the
// parts the flagged rows after that declaration charged the cart on the Edge
// (unplacedParts): parts the Edge took off or put on it that Core placed on no
// cart, which move no count; not a catch-up's (RowCatchUp), whose bins the
// doubt list names by CatchUpBins.
// PIN: TestFold_AFlaggedRowCountsThePartsItChargedTheCart
type Folded struct {
	Count    int
	Declared bool
	From     Declaration
	Rows     int
	Flagged  int
}

type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// Fold is cart's count folded from its latest declaration and the verdicts
// after it: at the declaration's station, the rows above its anchor; else
// the rows of a stay that began after its stamp. Two statements (FoldCarts).
func Fold(q querier, cart int64) (Folded, error) {
	fs, err := FoldCarts(q, []int64{cart})
	if err != nil {
		return Folded{}, err
	}
	return fs[cart], nil
}

// FoldCarts is Fold for every cart in carts at once, each folded alone: two
// statements whatever their number. A cart with no declaration and no verdict
// folds to the zero Folded. The second statement reads the cart's flagged rows
// (but a catch-up's, RowCatchUp) beside the ones it adds, after the
// declaration by the same test, and a flagged draw's or hold's body from its
// row of the log in a CASE, which should read the log for those rows and for
// no other.
// PIN: TestFold_ManyCartsFoldEachAsOne
// PIN: TestInventoryLoop_FlaggedDrawsListTheBinUntilAPersonCountsIt
func FoldCarts(q querier, carts []int64) (map[int64]Folded, error) {
	out := make(map[int64]Folded, len(carts))
	if len(carts) == 0 {
		return out, nil
	}
	decls, err := declarationsOf(q, carts)
	if err != nil {
		return nil, err
	}
	for _, cart := range carts {
		var f Folded
		f.From, f.Declared = latestOf(decls[cart])
		f.Count = f.From.Count
		out[cart] = f
	}
	rows, err := q.Query(`SELECT v.cart, v.station_uid, v.era, v.id, v.kind, v.verdict, v.parts,
		       `+verdictStaySQL+`,
		       CASE WHEN v.verdict = $3 AND v.kind = ANY($4::text[]) THEN (SELECT s.body FROM station_log s
		            WHERE s.station_uid = v.station_uid AND s.era = v.era AND s.id = v.id) END
		FROM station_log_verdicts v
		WHERE v.cart = ANY($1::bigint[])
		  AND (v.verdict = ANY($2::text[]) AND v.parts <> 0 OR v.verdict = $3 AND v.m6_row IS DISTINCT FROM $5)
		  AND `+CountsSQL("v"),
		carts, []string{VerdictStands, VerdictChargedTo}, VerdictFlagged, []string{KindDraw, KindHoldCarried}, RowCatchUp)
	if err != nil {
		return nil, fmt.Errorf("fold %d carts: %w", len(carts), err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cart, era, id, stay    int64
			station, kind, verdict string
			parts                  int
			body                   []byte
		)
		if err := rows.Scan(&cart, &station, &era, &id, &kind, &verdict, &parts, &stay, &body); err != nil {
			return nil, fmt.Errorf("fold %d carts: %w", len(carts), err)
		}
		f := out[cart]
		if f.Declared && !f.From.precedes(station, era, id, stay) {
			continue
		}
		if verdict == VerdictFlagged {
			f.Flagged += unplacedParts(kind, body)
		} else {
			f.Count += parts
			f.Rows++
		}
		out[cart] = f
	}
	return out, rows.Err()
}

// unplacedParts is the parts a flagged row of kind, its body from the log
// (JSON; nil for none read), charged its cart on the Edge: a hold carried onto
// a cart charged its count, as the judging reads it (decodeCartRow); a draw
// charged the parts of its outcome when that outcome's effect is the cart's
// (effectOf), and none for a no-cart stroke logged while the seat held a cart
// of another part or a closed one. 0 for any other row.
// PIN: TestUnplacedParts_AFlaggedRowsPartsAreThoseItChargedTheCart
func unplacedParts(kind string, body []byte) int {
	switch kind {
	case KindHoldCarried:
		var b changeBody
		if json.Unmarshal(body, &b) != nil || b.Count == nil {
			return 0
		}
		return *b.Count
	case KindDraw:
		var b drawBody
		if json.Unmarshal(body, &b) != nil {
			return 0
		}
		if effect, n := effectOf(b.Out); effect == EffectCart {
			return n
		}
	}
	return 0
}

// latestOf is the latest of a cart's declarations (laterThan), the one its
// fold starts from; false for none.
func latestOf(ds []Declaration) (Declaration, bool) {
	var (
		latest Declaration
		found  bool
	)
	for _, d := range ds {
		if !found || d.laterThan(latest) {
			latest, found = d, true
		}
	}
	return latest, found
}

// precedes reports whether d was declared before the verdict at row (era, id)
// of station, in the stay that began at stamp stay. PurgeOldVerdicts keeps
// by the same test in SQL: a change here is a change there.
// PIN: TestFold_ACartFoldsTheSameAfterThePurge
func (d Declaration) precedes(station string, era, id, stay int64) bool {
	if d.Station != "" && station == d.Station {
		return era > d.Era || (era == d.Era && id > d.Anchor)
	}
	return stay > d.Stamp
}

// verdictStaySQL is the stamp a verdict v places its draw at against a
// declaration made at no log row (Declaration.precedes' stay): the stamp its
// cart's stay began (Verdict.StaySeq), else its told stamp, else 0. The fold,
// the purge that must never change a fold, the cutover's count and the
// catch-ups' listing read it, so they agree.
// PIN: TestFold_ADrawOnAnArrivalCountsAfterACountMadeBeforeIt
const verdictStaySQL = `COALESCE(v.stay_seq, v.told, 0)`

// declarationsOf is each cart's declarations in write order, by cart. One
// statement.
func declarationsOf(q querier, carts []int64) (map[int64][]Declaration, error) {
	rows, err := q.Query(`SELECT bin_id, id, count, op, COALESCE(station_uid, ''), COALESCE(era, 0), COALESCE(anchor, 0),
		edge, stamp FROM bin_declarations WHERE bin_id = ANY($1::bigint[]) ORDER BY bin_id, id`, carts)
	if err != nil {
		return nil, fmt.Errorf("read %d carts' declarations: %w", len(carts), err)
	}
	defer rows.Close()
	out := map[int64][]Declaration{}
	for rows.Next() {
		var (
			cart int64
			d    Declaration
		)
		if err := rows.Scan(&cart, &d.ID, &d.Count, &d.Op, &d.Station, &d.Era, &d.Anchor, &d.Edge, &d.Stamp); err != nil {
			return nil, fmt.Errorf("read %d carts' declarations: %w", len(carts), err)
		}
		out[cart] = append(out[cart], d)
	}
	return out, rows.Err()
}
