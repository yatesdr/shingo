package main

import (
	"database/sql"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestSeedEdge_ClaimConfigRoundTrips: the claim config the claim editor sets
// (changeover_evac_nodes, key_route, key_task, allowed_payload_codes) survives
// the seeder, so staged tooling evacuation, evacuation-destination marks, the
// loader card and key routes can be set by a scenario at all.
//
// Scar: the seeder wrote allowed_payload_codes comma-joined while the store
// reads it with json.Unmarshal and discards the error, so every list a
// scenario declared decoded to nothing and the claim came up unrestricted:
// silent, because nil is a legal "no list".
func TestSeedEdge_ClaimConfigRoundTrips(t *testing.T) {
	t.Parallel()
	db, _, _ := openSeededEdge(t)

	var positions, route, task, allowed, refill string
	err := db.QueryRow(`
		SELECT changeover_evac_nodes,
		       key_route, key_task, allowed_payload_codes, refill_by
		  FROM style_node_claims c
		  JOIN styles s ON s.id = c.style_id
		 WHERE c.core_node_name = 'PLN_001' AND s.name = 'PRESS-1-RUN'`).
		Scan(&positions, &route, &task, &allowed, &refill)
	if err == sql.ErrNoRows {
		t.Fatal("the press-index claim was not seeded at all")
	}
	testutil.MustNoErr(t, err, "read seeded claim")

	// JSON ARRAYS, because that is what the edge store reads back. A comma join
	// decodes to nothing and reads as "not configured".
	if want := `["PLN_001","PLN_002"]`; positions != want {
		t.Errorf("changeover_evac_nodes = %q, want %q — the store reads this with "+
			"json.Unmarshal and discards the error, so a wrong encoding is silent", positions, want)
	}
	if want := `["WP_AISLE_S","WP_AISLE_N"]`; route != want {
		t.Errorf("key_route = %q, want %q — ORDER IS MEANINGFUL to the fleet, so a "+
			"round trip that sorts or re-orders is a different route", route, want)
	}
	if want := `["PANEL-LH","PANEL-RH"]`; allowed != want {
		t.Errorf("allowed_payload_codes = %q, want %q", allowed, want)
	}
	if task != "unload" {
		t.Errorf("key_task = %q, want unload", task)
	}
	// The stored word the Edge reads (protocol.RefillBy), not a 0/1 flag.
	if refill != string(protocol.RefillByIndexRobot) {
		t.Errorf("refill_by = %q, want %q", refill, protocol.RefillByIndexRobot)
	}
}
