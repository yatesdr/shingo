package plantclaims

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"

	"shingocore/store/internal/helpers"
)

// claimedCart is a cart standing at a node a replace's station newly claims.
type claimedCart struct {
	bin, node int64
}

// newlyClaimed is the nodes a replace's claims and positions name that its
// station did not claim through this process before it: all of them when the
// process named no station or another; none for no station.
func newlyClaimed(prev, station string, before map[string]bool, positionsBefore []string, after map[string]bool,
	positions []string) []string {
	if station == "" {
		return nil
	}
	var out []string
	for _, n := range append(slices.Sorted(maps.Keys(after)), positions...) {
		if slices.Contains(out, n) || (prev == station && (before[n] || slices.Contains(positionsBefore, n))) {
			continue
		}
		out = append(out, n)
	}
	return out
}

// cartsAtNewlyClaimed is the carts standing at names that station claims
// through no other process, in bin order. It reads the mirror between the
// process's styles' delete and their insert, when ClaimingStationsSQL holds
// the other processes only. One statement; none for no names.
func cartsAtNewlyClaimed(tx *sql.Tx, station string, names []string) ([]claimedCart, error) {
	if len(names) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(`SELECT b.id, n.id FROM nodes n JOIN bins b ON b.node_id = n.id
		WHERE n.name = ANY($1::text[]) AND b.status <> 'retired'
		  AND $2 NOT IN (`+helpers.ClaimingStationsSQL("n.name")+`)
		ORDER BY b.id`, names, station)
	if err != nil {
		return nil, fmt.Errorf("read the carts at the nodes %s newly claims: %w", station, err)
	}
	defer rows.Close()
	var out []claimedCart
	for rows.Next() {
		var c claimedCart
		if err := rows.Scan(&c.bin, &c.node); err != nil {
			return nil, fmt.Errorf("read the carts at the nodes %s newly claims: %w", station, err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// placeClaimedCarts writes one placement per cart at a node a station newly
// claims, after the claim's insert, as v199 placed each cart at a claimed node
// at the upgrade: a fresh stamp, naming the node's one claimant at its era and
// applied row as LockMovesTx locks them (WritePlacementTx). It names the node
// as left and reached: the cart stays, and a seat holding it keeps its stay. A
// cart that moved since the read is skipped. Two statements, and two a cart.
// PIN: TestCount_ACartAtANodeAStationNewlyClaimsCountsItsSeatsDraws
// PIN: TestPlacement_AClaimUndoneAndMadeAgainPlacesItsCartEachTime
func placeClaimedCarts(tx *sql.Tx, carts []claimedCart) error {
	if len(carts) == 0 {
		return nil
	}
	intents := make([]helpers.MoveIntent, 0, len(carts))
	for _, c := range carts {
		intents = append(intents, helpers.MoveIntent{BinID: c.bin, To: c.node})
	}
	m, err := helpers.LockMovesTx(tx, intents...)
	if err != nil {
		return err
	}
	for _, c := range carts {
		if from := m.From(c.bin); !from.Found || from.ID != c.node {
			continue
		}
		var seq int64
		if err := tx.QueryRow(`SELECT nextval('bin_placement_seq')`).Scan(&seq); err != nil {
			return fmt.Errorf("draw the placement stamp of bin %d: %w", c.bin, err)
		}
		if err := helpers.WritePlacementTx(tx, m, helpers.Placement{Seq: seq, BinID: c.bin,
			Source: helpers.PlacedByClaim, From: c.node, To: c.node}); err != nil {
			return err
		}
	}
	return nil
}
