package stationlog

import "fmt"

// WholeFoldForTest is FoldCarts as it read before its read was bounded: every
// verdict Core keeps of the carts, the ones their latest declaration does not
// precede dropped in Go (precedes). The bounded read should count every cart
// as it does; it is kept to ask that.
// PIN: TestFold_TheBoundedReadCountsEveryCartAsTheWholeRead
func WholeFoldForTest(q querier, carts []int64) (map[int64]Folded, error) {
	decls, err := declarationsOf(q, carts)
	if err != nil {
		return nil, err
	}
	out := map[int64]Folded{}
	for _, cart := range carts {
		var f Folded
		f.From, f.Declared = latestOf(decls[cart])
		f.Count = f.From.Count
		out[cart] = f
	}
	rows, err := q.Query(`SELECT v.cart, v.station_uid, v.era, v.id, v.kind, v.verdict, v.parts, `+verdictStaySQL+`,
		       CASE WHEN v.verdict = $3 AND v.kind = ANY($4::text[]) THEN (SELECT s.body FROM station_log s
		            WHERE s.station_uid = v.station_uid AND s.era = v.era AND s.id = v.id) END
		FROM station_log_verdicts v
		WHERE v.cart = ANY($1::bigint[])
		  AND (v.verdict = ANY($2::text[]) AND v.parts <> 0 OR v.verdict = $3 AND v.m6_row IS DISTINCT FROM $5)
		  AND `+CountsSQL("v"),
		carts, []string{VerdictStands, VerdictChargedTo}, VerdictFlagged, []string{KindDraw, KindHoldCarried}, RowCatchUp)
	if err != nil {
		return nil, fmt.Errorf("fold %d carts whole: %w", len(carts), err)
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
			return nil, fmt.Errorf("fold %d carts whole: %w", len(carts), err)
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

// OwnReleasePrefix is ownReleasePrefix.
const OwnReleasePrefix = ownReleasePrefix
