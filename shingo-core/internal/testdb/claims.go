package testdb

import (
	"slices"
	"testing"

	"shingocore/store"
)

// MirrorBeforeOneStation runs mirror as Core mirrored a report before one
// node, one station (plantclaims.ReplaceProcessFromStation refuses a node
// another station holds): holder's holds are hidden from the refusal while
// mirror runs (its processes' process_styles.station_uid read NULL) and given
// back after, so what mirror sends through the product's own door is mirrored
// whole, and the double claim it leaves is the one a plant upgraded with one
// carries. mirror must not report a process of holder's.
func MirrorBeforeOneStation(t testing.TB, db *store.DB, holder string, mirror func()) {
	t.Helper()
	rows, err := db.Query(`UPDATE process_styles SET station_uid = NULL WHERE station_uid = $1 RETURNING process_id`, holder)
	if err != nil {
		t.Fatalf("hide the holds of %s: %v", holder, err)
	}
	var processes []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatalf("hide the holds of %s: %v", holder, err)
		}
		if !slices.Contains(processes, p) {
			processes = append(processes, p)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("hide the holds of %s: %v", holder, err)
	}
	rows.Close()
	if len(processes) == 0 {
		t.Fatalf("%s holds nothing in Core's mirror: there is no double claim to make", holder)
	}
	mirror()
	if _, err := db.Exec(`UPDATE process_styles SET station_uid = $1 WHERE process_id = ANY($2::text[])`, holder, processes); err != nil {
		t.Fatalf("give back the holds of %s: %v", holder, err)
	}
}
