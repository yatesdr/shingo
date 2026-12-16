package stationlog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
)

// catch_ups.go: the bins /inventory's doubt list names for the catch-ups the
// table judged at RowCatchUp (CatchUpBins).

// The kinds of a CatchUpBin.
const (
	// CatchUpCharged is the bin a catch-up was charged to: the one cart that
	// arrived in its stretch (stretchArrival).
	CatchUpCharged = "charged"
	// CatchUpNoBin is a bin at the seat across a catch-up charged to no bin.
	CatchUpNoBin = "no_bin"
	// CatchUpLeft is the bin at the seat when a charged catch-up's stretch
	// began, which left in it.
	CatchUpLeft = "left"
)

// CatchUpBin is a bin the doubt list names for catch-ups (CatchUpBins): its
// label, the node it stands at ("" for none), its part, its count at Core,
// its kind, and the parts of the catch-ups that name it so.
type CatchUpBin struct {
	ID          int64
	Label       string
	Node        string
	PayloadCode string
	UOP         int
	Kind        string
	Parts       int
}

// Confirmers are the declaration ops by which a person confirms a bin's
// count: Ops by themselves (a clear, a count a person made); Typed where the
// release's order also has an Override ledger row, the count the person typed
// in place of the station's own.
type Confirmers struct {
	Ops      []string
	Typed    []string
	Override string
}

// lateBin is one bin a catch-up names, before the declarations are read: the
// catch-up's key, the bin, the stamp its stay at the seat began (the draw's
// own for the Edge's cart named by no placement: edges), its kind and parts,
// where the stretch began: the told stamp (from) and the told row that told
// the seat it (fromRow; the catch-up's own where the log holds none), and for
// the bin a split charged, the seat's cart at the stop (old), the draw's seat
// and the row of the old cart's end the split read (oldRelease, endOf; 0 for
// none).
type lateBin struct {
	station         string
	era, id         int64
	bin, stay       int64
	edges           bool
	kind            string
	parts           int
	from, fromRow   int64
	old, oldRelease int64
	seat            int64
	label, node     string
	part            string
	uop             int
}

// CatchUpBins is each bin, not retired, a catch-up judged at RowCatchUp
// leaves in doubt, with its parts: the bin it was charged to (CatchUpCharged,
// the parts charged) and the one at the seat when its stretch began, which
// left (CatchUpLeft, the parts read late); for one flagged, each bin at the
// seat from its told stamp before the stop (the draw's own where the Edge kept
// none) to the draw, and the Edge's (CatchUpNoBin, the rest its verdict kept).
// A bin named with no parts is not listed; one leaves at its next declaration
// after the catch-up's row (listed), or where a person confirmed it (listed,
// confirmedSplit). Each bin and kind once, parts summed, in bin id order.
// Three statements, and one per catch-up a split charged (endOf).
// PIN: TestDoubt_ACatchUpListsItsBinsUntilEachIsCountedOrConfirmed
// PIN: TestDoubt_ASplitAPersonConfirmedListsNeitherBin
func CatchUpBins(q querier, confirmers Confirmers) ([]CatchUpBin, error) {
	// The row is in the text, not a parameter, so a cached statement's generic
	// plan can still use the partial index on m6_row = 2 (store's v216).
	rows, err := q.Query(`WITH cu AS (
			SELECT v.station_uid AS st, v.era, v.id, v.verdict, COALESCE(v.cart, 0) AS cart, v.parts,
			       `+verdictStaySQL+` AS stay, v.node, n.id AS node_id, s.body, s.applied_at,
			       COALESCE(CASE WHEN jsonb_typeof(s.body->'told_before') = 'number'
			                THEN (s.body->>'told_before')::numeric::bigint END, v.told) AS fr
			  FROM station_log_verdicts v
			  JOIN station_log s ON s.station_uid = v.station_uid AND s.era = v.era AND s.id = v.id
			  JOIN nodes n ON n.name = v.node
			 WHERE v.kind = $1 AND v.m6_row = `+strconv.Itoa(RowCatchUp)+` AND v.told IS NOT NULL AND `+CountsSQL("v")+`),
		start AS (
			SELECT cu.*, o.bin_id AS old_bin, o.seq AS old_stay,
			       COALESCE((SELECT max(t.id) FROM station_log t WHERE t.station_uid = cu.st AND t.era = cu.era
			             AND t.kind = $2 AND t.id < cu.id AND t.body->>'node' = cu.node
			             AND jsonb_typeof(t.body->'stamp') = 'number' AND (t.body->>'stamp')::numeric = cu.fr),
			                cu.id) AS from_row
			  FROM cu
			  LEFT JOIN LATERAL (SELECT p.bin_id, p.seq FROM bin_placements p
			         WHERE p.to_node_id = cu.node_id AND p.seq <= cu.fr ORDER BY p.seq DESC LIMIT 1) o
			    ON NOT EXISTS (SELECT 1 FROM bin_placements l WHERE l.bin_id = o.bin_id AND l.from_node_id = cu.node_id
			         AND l.seq > o.seq AND l.seq <= cu.fr)),
		named AS (
			SELECT st, era, id, cart AS bin_id, stay, $3 AS kind, false AS edges, body, fr, from_row,
			       abs(parts) AS charged, node
			  FROM start WHERE verdict = $4
			UNION ALL
			SELECT st, era, id, old_bin, old_stay, $5, false, body, fr, from_row, NULL, node
			  FROM start WHERE verdict = $4 AND old_bin <> cart
			UNION ALL
			SELECT st, era, id, old_bin, old_stay, $6, false, body, fr, from_row, abs(parts), node
			  FROM start WHERE verdict = $7 AND old_bin IS NOT NULL
			UNION ALL
			SELECT st, era, id, cart, stay, $6, true, body, fr, from_row, abs(parts), node
			  FROM start WHERE verdict = $7 AND cart <> 0
			UNION ALL
			SELECT s.st, s.era, s.id, a.bin_id, a.seq, $6, false, s.body, s.fr, s.from_row, abs(s.parts), s.node
			  FROM start s JOIN bin_placements a ON a.to_node_id = s.node_id AND a.seq > s.fr
			 WHERE s.verdict = $7 AND NOT (CASE WHEN a.to_station_uid = s.st
			        THEN a.to_era > s.era OR a.to_era = s.era AND a.to_applied >= s.id
			        ELSE a.placed_at >= s.applied_at END))
		SELECT m.st, m.era, m.id, m.bin_id, m.stay, m.kind, m.edges, m.body, m.fr, m.from_row, m.charged, m.node,
		       b.label, COALESCE(nd.name, ''), b.payload_code, b.uop_remaining
		  FROM named m JOIN bins b ON b.id = m.bin_id LEFT JOIN nodes nd ON nd.id = b.node_id
		 WHERE b.status <> 'retired'`,
		KindDraw, KindTold, CatchUpCharged, VerdictChargedTo, CatchUpLeft, CatchUpNoBin, VerdictFlagged)
	if err != nil {
		return nil, fmt.Errorf("read the bins catch-ups left in doubt: %w", err)
	}
	type key struct {
		station      string
		era, id, bin int64
		kind         string
	}
	named := map[key]*lateBin{}
	var (
		bins   []int64
		splits []*lateBin
		seats  = map[*lateBin]string{}
	)
	for rows.Next() {
		var (
			b       lateBin
			body    []byte
			charged sql.NullInt64
			seat    string
		)
		if err := rows.Scan(&b.station, &b.era, &b.id, &b.bin, &b.stay, &b.kind, &b.edges, &body, &b.from, &b.fromRow,
			&charged, &seat, &b.label, &b.node, &b.part, &b.uop); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the bins catch-ups left in doubt: %w", err)
		}
		var d drawBody
		if json.Unmarshal(body, &d) == nil {
			_, n := effectOf(d.Out)
			b.parts = max(n, -n)
			if b.kind == CatchUpCharged && d.CartBefore != 0 && d.CountBefore != nil && d.ToldBefore != nil {
				b.old, b.seat = d.CartBefore, d.Seat
			}
		}
		if charged.Valid {
			b.parts = int(charged.Int64)
		}
		if b.parts == 0 {
			continue
		}
		k := key{b.station, b.era, b.id, b.bin, b.kind}
		if seen, ok := named[k]; ok {
			seen.stayAt(b)
			continue
		}
		named[k] = &b
		bins = append(bins, b.bin)
		if b.old != 0 {
			splits, seats[&b] = append(splits, &b), seat
			bins = append(bins, b.old)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("read the bins catch-ups left in doubt: %w", err)
	}
	if len(named) == 0 {
		return nil, nil
	}
	for _, b := range splits {
		var err error
		if b.oldRelease, _, err = endOf(q, b.station, b.era, b.id, seats[b], b.seat, b.old, b.from); err != nil {
			return nil, err
		}
	}
	decls, err := declarationsOf(q, bins)
	if err != nil {
		return nil, err
	}
	confirmed, err := confirmedDeclarations(q, bins, confirmers)
	if err != nil {
		return nil, err
	}
	type item struct {
		bin  int64
		kind string
	}
	sums := map[item]*CatchUpBin{}
	for _, b := range named {
		if !b.listed(decls[b.bin], confirmed) || b.confirmedSplit(decls[b.old], confirmed) {
			continue
		}
		it := item{b.bin, b.kind}
		if c, ok := sums[it]; ok {
			c.Parts += b.parts
			continue
		}
		sums[it] = &CatchUpBin{ID: b.bin, Label: b.label, Node: b.node, PayloadCode: b.part, UOP: b.uop, Kind: b.kind,
			Parts: b.parts}
	}
	out := make([]CatchUpBin, 0, len(sums))
	for _, c := range sums {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Kind < out[j].Kind
	})
	return out, nil
}

// stayAt keeps, for a bin a catch-up names twice, the stamp of its latest
// stay at the seat before the draw: a placement's over the draw's own.
func (b *lateBin) stayAt(o lateBin) {
	switch {
	case o.edges:
	case b.edges:
		b.stay, b.edges = o.stay, false
	default:
		b.stay = max(b.stay, o.stay)
	}
}

// listed reports whether b stays named, given its bin's declarations and the
// ids of those a person confirmed (Confirmers): no declaration after the
// catch-up's row by the fold's test at its own stay (precedes), and, but for
// the bin it was charged to, none a person confirmed after the told row that
// began the stretch.
func (b *lateBin) listed(decls []Declaration, confirmed map[int64]bool) bool {
	for _, d := range decls {
		if !d.precedes(b.station, b.era, b.id, b.stay) {
			return false
		}
		if b.kind != CatchUpCharged && confirmed[d.ID] && !d.precedes(b.station, b.era, b.fromRow+1, b.from+1) {
			return false
		}
	}
	return true
}

// confirmedSplit reports whether b is the bin a split charged where a person
// confirmed the count of the old cart's end the split read: a declaration
// among old's that a person confirmed, anchored at that end's row. Neither
// bin is listed then; a release at the station's own
// number confirms nothing. The split is not exact: parts read between the
// person's count and the old cart's lift are in the rest and go on the bin it
// charged, unlisted.
func (b *lateBin) confirmedSplit(old []Declaration, confirmed map[int64]bool) bool {
	if b.oldRelease == 0 {
		return false
	}
	for _, d := range old {
		if confirmed[d.ID] && d.Station == b.station && d.Era == b.era && d.Anchor == b.oldRelease {
			return true
		}
	}
	return false
}

// confirmedDeclarations is the ids of the declarations of bins a person
// confirmed (Confirmers): an op of Ops, or one of Typed whose ledger row (the
// one its declaration's transaction wrote beside it, so stamped alike) names
// an order that also has an Override row for the bin. One statement.
func confirmedDeclarations(q querier, bins []int64, c Confirmers) (map[int64]bool, error) {
	rows, err := q.Query(`SELECT d.id FROM bin_declarations d
		WHERE d.bin_id = ANY($1::bigint[]) AND (d.op = ANY($2::text[]) OR d.op = ANY($3::text[]) AND EXISTS (
		      SELECT 1 FROM bin_uop_ledger r
		        JOIN bin_uop_ledger o ON o.bin_id = r.bin_id AND o.order_id = r.order_id AND o.op = $4
		       WHERE r.bin_id = d.bin_id AND r.op = d.op AND r.applied_at = d.declared_at))`,
		bins, c.Ops, c.Typed, c.Override)
	if err != nil {
		return nil, fmt.Errorf("read the counts a person confirmed: %w", err)
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read the counts a person confirmed: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}
