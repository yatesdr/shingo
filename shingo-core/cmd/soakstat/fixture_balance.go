package main

import (
	"database/sql"
	"fmt"
	"strings"

	"shingocore/store/bins"
	"shingocore/store/stationlog"
)

// measureBalance is [S.2] FIXTURE BALANCE: per payload, what it made and drew
// against the carrier pool it rides. A sim fixture that makes a payload faster
// than its stations draw it fills that pool with fulls and takes the market's
// slots, and every order needing an empty of the type waits: the honest state
// of an unbalanced plant, which the stranded table reads as a Core jam.
const (
	measureBalance = "[S.2] FIXTURE BALANCE"
	balanceOver    = 1.10
)

type payloadBalance struct {
	payload, binType string
	made, drawn      int
	capacity         int
	pool, fullOfIt   int
}

// over reports whether the payload was made more than balanceOver faster than
// drawn, by at least one carrier's worth (uop_capacity), so a run that ends
// between two swaps is not flagged on one bin. A payload with no consume tick
// (drained by an unloader, or delivered and never ticked) is reported, not
// judged. A flag is a fixture finding, not a violation.
// PIN: TestFixtureBalance_BothDirectionsAreFlaggedOnTheSameMargin
func (b payloadBalance) over() bool {
	return b.drawn > 0 && float64(b.made) > float64(b.drawn)*balanceOver && b.made-b.drawn >= max(b.capacity, 1)
}

// under is over's mirror: drawn faster than made past the same margin and the
// same carrier's worth. An under-made payload is the same fixture fault: its
// welds wait on fulls the presses cannot make, which reads as a Core material
// wait. A payload with no produce tick (a loader's) is not judged.
func (b payloadBalance) under() bool {
	return b.made > 0 && float64(b.drawn) > float64(b.made)*balanceOver && b.drawn-b.made >= max(b.capacity, 1)
}

func (b payloadBalance) flag() string {
	return fmt.Sprintf("FIXTURE: %s made %d, drawn %d (%+.0f%%) on %s's pool of %d carriers, %d full of %s at the end",
		b.payload, b.made, b.drawn, 100*(float64(b.made)/float64(b.drawn)-1), b.binType, b.pool, b.fullOfIt, b.payload)
}

// fixtureBalance reads each ticked payload's made and drawn units, its carrier
// type (the type most of its bins are), that type's pool, and how many of the
// pool hold the payload with stock at the end, in one statement. Made and drawn
// are the carts' produce and consume strokes (stationlog.CartRowsSQL, each once
// from the ledger or a station's log), the stations' own count:
// simcalc's nameplate rate overstates a weld, which cycles only while every
// carrier it needs is in place. A press ticks into an empty, unlabelled
// carrier, so a produce tick with no code counts for the payload its node's
// labelled ticks name most, and not at all at a node with none.
// Scar: soakstat-balance-made-by-node
// PIN: TestFixtureBalance_AnOverMadePayloadIsFlagged (the ledger read)
// PIN: TestCartRows_TheSameRowsBeforeAndAfterTheFlip
func fixtureBalance(db *sql.DB) ([]payloadBalance, error) {
	rows, err := db.Query(`
		WITH ticks AS (
			SELECT node_id, reason, payload_code, ABS(parts) AS u
			FROM (` + stationlog.CartRowsSQL() + `) c WHERE reason IN ('produce_tick', 'consume_tick')),
		node_makes AS (
			SELECT DISTINCT ON (node_id) node_id, payload_code AS p
			FROM ticks WHERE reason = 'produce_tick' AND payload_code <> ''
			GROUP BY node_id, payload_code
			ORDER BY node_id, COUNT(*) DESC, payload_code),
		flow AS (
			SELECT COALESCE(NULLIF(t.payload_code, ''), nm.p) AS p,
			       COALESCE(SUM(t.u) FILTER (WHERE t.reason = 'produce_tick'), 0) AS made,
			       COALESCE(SUM(t.u) FILTER (WHERE t.reason = 'consume_tick'), 0) AS drawn
			FROM ticks t LEFT JOIN node_makes nm ON nm.node_id = t.node_id AND t.reason = 'produce_tick'
			WHERE COALESCE(NULLIF(t.payload_code, ''), nm.p) IS NOT NULL
			GROUP BY 1),
		carrier AS (
			SELECT DISTINCT ON (b.payload_code) b.payload_code AS p, b.bin_type_id AS t
			FROM bins b WHERE b.payload_code <> ''
			GROUP BY b.payload_code, b.bin_type_id
			ORDER BY b.payload_code, COUNT(*) DESC, b.bin_type_id)
		SELECT f.p, COALESCE(bt.code, '?'), f.made, f.drawn, COALESCE(pl.uop_capacity, 0),
		       (SELECT COUNT(*) FROM bins b WHERE b.bin_type_id = c.t AND b.status <> 'retired'),
		       (SELECT COUNT(*) FROM bins b WHERE b.bin_type_id = c.t AND b.payload_code = f.p
		          AND ` + bins.StockSQL("b") + `)
		FROM flow f
		LEFT JOIN carrier c ON c.p = f.p
		LEFT JOIN bin_types bt ON bt.id = c.t
		LEFT JOIN payloads pl ON pl.code = f.p
		ORDER BY f.p`)
	if err != nil {
		return nil, fmt.Errorf("fixture balance: %w", err)
	}
	defer rows.Close()
	var out []payloadBalance
	for rows.Next() {
		var b payloadBalance
		if err := rows.Scan(&b.payload, &b.binType, &b.made, &b.drawn, &b.capacity, &b.pool, &b.fullOfIt); err != nil {
			return nil, fmt.Errorf("fixture balance: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// printBalance writes the section: every ticked payload, then its flags.
func printBalance(bal []payloadBalance, unrun bool) {
	fmt.Printf("%s", measureBalance)
	if unrun {
		fmt.Println("  FAILED-TO-RUN")
		fmt.Println()
		return
	}
	fmt.Printf("  made vs drawn per payload, flagged past %.0f%% either way and one carrier\n", 100*(balanceOver-1))
	fmt.Printf("        %-10s %-12s %7s %7s %10s\n", "payload", "carrier", "made", "drawn", "pool/full")
	var flags []string
	for _, b := range bal {
		drawn := fmt.Sprint(b.drawn)
		if b.drawn == 0 {
			drawn = "-"
		}
		fmt.Printf("        %-10s %-12s %7d %7s %6d/%-3d\n", b.payload, b.binType, b.made, drawn, b.pool, b.fullOfIt)
		if b.over() || b.under() {
			flags = append(flags, b.flag())
		}
	}
	if len(flags) == 0 {
		fmt.Println("        balanced: no payload made or drawn more than 10% faster than the other")
	}
	for _, f := range flags {
		fmt.Printf("        %s\n", f)
	}
	fmt.Println()
}

// balanceFlags is the one-line form for the summary: "fixture balanced" or the
// flagged payloads, each direction named.
func balanceFlags(bal []payloadBalance) string {
	var over, under []string
	for _, b := range bal {
		switch {
		case b.over():
			over = append(over, b.payload)
		case b.under():
			under = append(under, b.payload)
		}
	}
	var parts []string
	if len(over) > 0 {
		parts = append(parts, "over-makes "+strings.Join(over, ","))
	}
	if len(under) > 0 {
		parts = append(parts, "under-makes "+strings.Join(under, ","))
	}
	if len(parts) == 0 {
		return "fixture balanced"
	}
	return "FIXTURE " + strings.Join(parts, ", ")
}
