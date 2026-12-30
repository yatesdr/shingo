package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
)

// keep_staged_refill_demand_test.go: a keep-staged refill is open demand, not an
// earmark. A forecaster on Core reads the refill's order as demand already open:
// the keeper writes no demand_origins_open row and holds nothing, and what it
// names on its ask, for Core to stamp on the order, is the live leg's episode or
// no_demand, nothing else.

func countOpenEpisodes(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM demand_origins_open`).Scan(&n), "count open episodes")
	return n
}

func TestKeepStaged_RefillIsAnOrderNotAHold(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, episode, class string }{
		{"idle line: no_demand", "", protocol.OriginClassNoDemand},
		{"live leg: attached to its episode", "floor-episode", protocol.OriginClassAttached},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID := keeperCell(t)
			if c.episode != "" {
				holdingSwap(t, db, nodeID)
				_, err := db.Exec(`UPDATE orders SET origin_id = ?, origin_class = ? WHERE process_node_id = ?`,
					c.episode, c.class, nodeID)
				testutil.MustNoErr(t, err, "the live leg carries its episode")
			}
			before := countOpenEpisodes(t, db)
			asks := sweeps(t, eng, 1)
			if len(asks) != 1 || asks[0].OriginID != c.episode || asks[0].OriginClass != c.class {
				t.Errorf("asked %+v, want one naming %q %s", asks, c.episode, c.class)
			}
			if after := countOpenEpisodes(t, db); after != before {
				t.Errorf("demand_origins_open rows %d -> %d: the keeper wrote a demand record", before, after)
			}
		})
	}
}
