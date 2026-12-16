package stationlog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"shingo/protocol"
)

// gap.go: the strokes a consume line makes after its bin's pickup and before
// the next bin's set-down, charged to the bin that left (chargeGap).

// ownReleasePrefix begins the op of every count a bin's own release declares
// (audit.ReleaseDeclarationOps, and the capture that emptied it) and of no
// other declaration. audit imports this package, so the ops are named by it.
// PIN: TestGap_TheReleasePrefixNamesTheReleaseOpsOnly
const ownReleasePrefix = "released_"

// gap is an empty seat's last stay: the cart, the stamp that began it there
// and the stamp it left on.
type gap struct{ cart, stay, left int64 }

// lastLeft is the stay the placements before d ended with the seat empty;
// false where they leave a cart there, or none ever left.
func (d DrawFacts) lastLeft() (gap, bool) {
	if d.Told == nil {
		return gap{}, false
	}
	before, _ := d.split(*d.Told)
	var at, last gap
	for _, p := range before {
		switch {
		case p.arrives():
			at, last = gap{cart: p.Cart, stay: p.Seq}, gap{}
		case p.Cart == at.cart:
			last, at = gap{cart: at.cart, stay: at.stay, left: p.Seq}, gap{}
		}
	}
	return last, last.cart != 0
}

// chargeGap is the verdict on draw d where it was made in a gap, and the parts
// it charges the cart that left: v, and 0, where it charges none. d is a
// consume draw with no cart on an empty seat (v, the table's row 3), live or a
// catch-up whose whole stretch was in the gap, and its part has a pack. It is
// charged at the stay that ended, below zero if need be, so the cart's release
// precedes it whichever Core takes first. A retired cart, or one that held
// another part, is charged none, and no cart is charged more once:
//   - it was set down at a claimed node since, or left straight to one;
//   - a count was declared for it since it left: a load, a clear or a person's
//     count. Its own release (ownReleasePrefix) is not one, however late;
//   - the gap has charged it one pack: the rest is on no cart (NoCartSince).
//
// The cart's row is locked first, in a statement of its own, so a set-down
// committing beside this page is waited for and then read.
// PIN: TestGap_StrokesAfterThePickupChargeTheBinThatLeft
// PIN: TestGap_ChargingStops, TestGap_OnePackIsTheMost, TestGap_WhatStaysOnNoBin
// PIN: TestGap_ASetDownCommittingBesideThePageStopsIt
func chargeGap(tx *sql.Tx, station string, d pendingDraw, f DrawFacts, v Verdict) (Verdict, int, error) {
	effect, parts := effectOf(d.out)
	if d.kind != KindDraw || d.role != protocol.ClaimRoleConsume || d.in.Pack <= 0 || effect != EffectNoCart ||
		v.Row != 3 || f.Cart != 0 || (f.CatchUp && f.toldMoved()) {
		return v, 0, nil
	}
	g, ok := f.lastLeft()
	if !ok {
		return v, 0, nil
	}
	var part string
	err := tx.QueryRow(`SELECT COALESCE(NULLIF(b.payload_code, ''),
		       (SELECT l.payload_code FROM bin_uop_ledger l WHERE l.bin_id = b.id AND l.payload_code <> ''
		         ORDER BY l.applied_at DESC, l.id DESC LIMIT 1), '')
		  FROM bins b WHERE b.id = $1 AND b.status <> 'retired' FOR UPDATE OF b`, g.cart).Scan(&part)
	if errors.Is(err, sql.ErrNoRows) {
		return v, 0, nil
	}
	if err != nil {
		return v, 0, fmt.Errorf("lock cart %d, which left before row %d: %w", g.cart, d.id, err)
	}
	if part != "" && !slices.Contains(f.Parts, part) {
		return v, 0, nil
	}
	var (
		ended   bool
		charged int
	)
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM bin_placements p WHERE p.bin_id = $1 AND p.seq >= $2
		            AND (p.to_station_uid IS NOT NULL OR p.to_claimed_by_several))
		    OR EXISTS (SELECT 1 FROM bin_declarations c WHERE c.bin_id = $1 AND c.stamp >= $2
		            AND NOT (c.edge AND c.station_uid = $3 AND starts_with(c.op, $6))),
		       COALESCE((SELECT -sum(v.parts) FROM station_log_verdicts v WHERE v.cart = $1 AND `+verdictStaySQL+` = $4
		            AND v.station_uid = $3 AND v.verdict = $5 AND v.m6_row = 3), 0)`,
		g.cart, g.left, station, g.stay, VerdictChargedTo, ownReleasePrefix).Scan(&ended, &charged); err != nil {
		return v, 0, fmt.Errorf("read what cart %d was charged since it left, at row %d: %w", g.cart, d.id, err)
	}
	n := min(parts, d.in.Pack-charged)
	if ended || n <= 0 {
		return v, 0, nil
	}
	return Verdict{Row: 3, ChargeTo: g.cart, StaySeq: g.stay}, n, nil
}
