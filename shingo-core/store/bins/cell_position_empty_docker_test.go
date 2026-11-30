//go:build docker

package bins_test

import (
	"database/sql"
	"errors"
	"testing"

	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/reservations"
)

// TestEmptyScan_SkipsACellsOwnPosition pins EmptyCarrierWhere's cell-position
// arm (linePositionSQL): the plant-wide scan leaves the empty on a claimed
// position and takes the same carrier at an unclaimed bank node, since an
// exclusion that swallowed the empties bank would starve every producer. Only
// the press node carries a style_claims row: the claim is the one difference.
//
// Scar: on the demo plant a retrieve_empty took the fresh empty a sequential
// A/B press kept on its parked side. Nothing delivers to a parked side, so the
// press could never flip: no evac of the full side, no place for the refill;
// three robots held and everything downstream starved.
func TestEmptyScan_SkipsACellsOwnPosition(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	// The press's parked side, and an ordinary bank position beside it.
	press := &nodes.Node{Name: "CELLPOS-PRESS-B", Enabled: true}
	if err := db.CreateNode(press); err != nil {
		t.Fatalf("create the press position: %v", err)
	}
	bank := &nodes.Node{Name: "CELLPOS-BANK-1", Enabled: true}
	if err := db.CreateNode(bank); err != nil {
		t.Fatalf("create the bank position: %v", err)
	}

	// ONLY the press position carries a claim. This is the whole discriminator.
	if _, err := db.Exec(`INSERT INTO style_claims
		(process_id, style_id, core_node_name, role, swap_mode, payload_code, allowed_payload_codes, uop_capacity, reorder_point, seq)
		VALUES ($1,$2,$3,'produce','sequential','', '[]', 0, 0, 0)`,
		"CELLPOS-PROC", "CELLPOS-STYLE", press.Name); err != nil {
		t.Fatalf("seed the press claim: %v", err)
	}

	// An identical empty carrier on each.
	parked := testdb.CreateBinAtNode(t, db, "", press.ID, "BIN-CELLPOS-PARKED")
	banked := testdb.CreateBinAtNode(t, db, "", bank.ID, "BIN-CELLPOS-BANK")

	found := map[int64]bool{}
	for i := 0; i < 4; i++ {
		// Take repeatedly: the scan returns one carrier, so a single call could
		// miss the parked one by luck of the ordering rather than by the rule.
		// A drained pool answers with sql.ErrNoRows rather than a nil bin — see
		// none_found_contract_test.go — so both shapes end the walk.
		b, err := db.FindEmptyCompatibleBin("", "", 0, bins.EmptyFence{}, reservations.DigAsker{}, domain.Height{})
		if errors.Is(err, sql.ErrNoRows) || b == nil {
			break
		}
		if err != nil {
			t.Fatalf("plant-wide empty scan: %v", err)
		}
		found[b.ID] = true
		// Claim it so the next call moves on.
		if _, err := db.Exec(`UPDATE bins SET locked=true WHERE id=$1`, b.ID); err != nil {
			t.Fatalf("take the carrier out of the pool: %v", err)
		}
	}

	if found[parked.ID] {
		t.Errorf("the plant-wide empty scan took the carrier parked on %s, which is a CLAIMED cell "+
			"position. That carrier is the cell's working stock — the bin its next A/B flip needs — "+
			"and harvesting it deadlocks the press: no bin on the parked side, so no flip; no flip, "+
			"so no evac; no evac, so the refill cannot place. Three robots and everything downstream",
			press.Name)
	}
	if !found[banked.ID] {
		t.Errorf("the scan did NOT take the carrier at %s, which carries no claim and is exactly what "+
			"the empty pool is for. An exclusion this broad starves every producer instead of "+
			"protecting one press", bank.Name)
	}
}

// TestEmptyScan_SkipsAPressCellsPairedPositions pins that a press-index cell's
// back position, which its claim names only by paired_core_node, is a cell
// position too: the scan leaves the empty on it and takes the bank's. That
// empty is the carrier the swap's index leg lifts to finish the cycle.
//
// Scar: in a sim, while a press-index swap pair waited for its keep-staged
// spare, the empties group's level keeper topped its pool up with the empty on
// the press's paired position. The index leg could then never reserve, nothing
// re-plans a parked pair, and the press held until a changeover cancelled the
// swap.
func TestEmptyScan_SkipsAPressCellsPairedPositions(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	head := &nodes.Node{Name: "CELLPOS-PI-HEAD", Enabled: true}
	deck := &nodes.Node{Name: "CELLPOS-PI-DECK", Enabled: true}
	bank := &nodes.Node{Name: "CELLPOS-PI-BANK", Enabled: true}
	for _, n := range []*nodes.Node{head, deck, bank} {
		if err := db.CreateNode(n); err != nil {
			t.Fatalf("create %s: %v", n.Name, err)
		}
	}

	if _, err := db.Exec(`INSERT INTO style_claims
		(process_id, style_id, core_node_name, paired_core_node, role, swap_mode,
		 payload_code, allowed_payload_codes, uop_capacity, reorder_point, seq)
		VALUES ($1,$2,$3,$4,'produce','two_robot_press_index','', '[]', 0, 0, 0)`,
		"CELLPOS-PI-PROC", "CELLPOS-PI-STYLE", head.Name, deck.Name); err != nil {
		t.Fatalf("seed the press-index claim: %v", err)
	}

	onDeck := testdb.CreateBinAtNode(t, db, "", deck.ID, "BIN-CELLPOS-PI-DECK")
	banked := testdb.CreateBinAtNode(t, db, "", bank.ID, "BIN-CELLPOS-PI-BANK")

	found := map[int64]bool{}
	for i := 0; i < 5; i++ {
		b, err := db.FindEmptyCompatibleBin("", "", 0, bins.EmptyFence{}, reservations.DigAsker{}, domain.Height{})
		if errors.Is(err, sql.ErrNoRows) || b == nil {
			break
		}
		if err != nil {
			t.Fatalf("plant-wide empty scan: %v", err)
		}
		found[b.ID] = true
		if _, err := db.Exec(`UPDATE bins SET locked=true WHERE id=$1`, b.ID); err != nil {
			t.Fatalf("take the carrier out of the pool: %v", err)
		}
	}

	for _, p := range []struct {
		bin  *bins.Bin
		node string
	}{{onDeck, deck.Name}} {
		if found[p.bin.ID] {
			t.Errorf("the plant-wide empty scan took the carrier on %s, a press-index cell's paired "+
				"position. The swap's index leg lifts that carrier; harvesting it leaves the pair "+
				"unable to reserve, and a parked pair is never re-planned", p.node)
		}
	}
	if !found[banked.ID] {
		t.Errorf("the scan did NOT take the carrier at %s, which carries no claim", bank.Name)
	}
}
