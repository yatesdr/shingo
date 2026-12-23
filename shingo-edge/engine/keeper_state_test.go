package engine

import (
	"context"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// keeper_state_test.go — the keeper rows (domain/keeper_state.go): the one
// write and its rank, a restart, the sweep's gate, and the tile's chip.

// holdAt writes held on keeper at the position through the one write, set at
// at, and reports whether it wrote.
func holdAt(t *testing.T, eng *Engine, nodeID int64, keeper domain.Keeper, held domain.KeeperHold, at time.Time, by string) bool {
	t.Helper()
	wrote, err := processes.HoldKeeper(eng.db.DB, nodeID, processes.KeeperHoldRow{Keeper: keeper, Held: held, At: at, By: by,
		Why: "fixture"})
	testutil.MustNoErr(t, err, "hold "+string(keeper))
	return wrote
}

// keeperRow reads keeper's row at the position through every read that
// carries it: the per-node and the sweep's batched runtime reads for
// auto-reorder, KeepStagedState for keep-staged.
func keeperRow(t *testing.T, eng *Engine, nodeID int64, keeper domain.Keeper) map[string]domain.KeeperState {
	t.Helper()
	if keeper == domain.KeeperKeepStaged {
		st, _, err := processes.KeepStagedState(eng.db.DB, nodeID)
		testutil.MustNoErr(t, err, "read keep-staged")
		return map[string]domain.KeeperState{"KeepStagedState": st}
	}
	one, err := eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the runtime row")
	batch, err := eng.db.ProcessNodeRuntimes([]int64{nodeID})
	testutil.MustNoErr(t, err, "read the runtime rows")
	return map[string]domain.KeeperState{"GetRuntime": one.AutoReorder, "RuntimesForNodes": batch[nodeID].AutoReorder}
}

// TestHoldKeeper_TheRankNeverStepsDown: for each keeper and every pair of
// kinds, a write over a held kind lands only when it ranks at or above it,
// and every read of the row reads the kind, the stamp and the who back. Equal
// kinds restamp: a burst of retries is one retry from the last. The other
// keeper's row is never touched.
func TestHoldKeeper_TheRankNeverStepsDown(t *testing.T) {
	t.Parallel()
	first := time.Date(2026, 11, 14, 8, 0, 0, 0, time.UTC)
	second := first.Add(3 * time.Minute)
	for _, keeper := range domain.Keepers {
		other := domain.KeeperKeepStaged
		if keeper == domain.KeeperKeepStaged {
			other = domain.KeeperAutoReorder
		}
		for _, held := range domain.KeeperHolds {
			for _, next := range domain.KeeperHolds {
				t.Run(string(keeper)+": "+string(held)+" then "+string(next), func(t *testing.T) {
					t.Parallel()
					eng, _, nodeID, _ := keeperFixture(t)
					if !holdAt(t, eng, nodeID, keeper, held, first, "first") {
						t.Fatalf("%q over no hold did not write", held)
					}
					lands := next.Rank() >= held.Rank()
					if got := holdAt(t, eng, nodeID, keeper, next, second, "second"); got != lands {
						t.Fatalf("%q over %q wrote = %v, want %v", next, held, got, lands)
					}
					want := domain.KeeperState{Held: held, At: first, By: "first", Why: "fixture"}
					if lands {
						want.Held, want.At, want.By = next, second, "second"
					}
					for name, st := range keeperRow(t, eng, nodeID, keeper) {
						if st.Held != want.Held || !st.At.Equal(want.At) || st.By != want.By || st.Why != want.Why {
							t.Errorf("%s reads %+v, want %+v", name, st, want)
						}
					}
					for name, st := range keeperRow(t, eng, nodeID, other) {
						if st.Held != domain.HoldNone {
							t.Errorf("%s reads %s held %q; only %s was written", name, other, st.Held, keeper)
						}
					}
				})
			}
		}
	}
}

// TestHoldKeeper_RefusesAKindThatDoesNotHold: none, the decided kinds and an
// unknown word are not holds a row stores; ending a hold is a restart's.
func TestHoldKeeper_RefusesAKindThatDoesNotHold(t *testing.T) {
	t.Parallel()
	eng, _, nodeID, _ := keeperFixture(t)
	for _, k := range []domain.KeeperHold{domain.HoldNone, domain.HoldLineOff, domain.HoldCount, "snoozed"} {
		if _, err := processes.HoldKeeper(eng.db.DB, nodeID, processes.KeeperHoldRow{Keeper: domain.KeeperAutoReorder,
			Held: k, At: time.Now()}); err == nil {
			t.Errorf("HoldKeeper(%q) wrote; it is not a hold", k)
		}
	}
}

// TestRestartKeepers_ARequestRestartsBothKeepers: a restart ends every kind of
// hold on the keepers it names, and only those, and stamps auto-reorder's
// restart (the idle rule's hour starts there); a position with no row gets
// one, running.
func TestRestartKeepers_ARequestRestartsBothKeepers(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		restart  []domain.Keeper
		stillOn  domain.Keeper // held after the restart; "" for none
		restamps bool
	}{
		{name: "both", restart: domain.Keepers, restamps: true},
		{name: "auto-reorder alone", restart: []domain.Keeper{domain.KeeperAutoReorder}, stillOn: domain.KeeperKeepStaged,
			restamps: true},
		{name: "keep-staged alone", restart: []domain.Keeper{domain.KeeperKeepStaged}, stillOn: domain.KeeperAutoReorder},
	} {
		for _, held := range domain.KeeperHolds {
			t.Run(tc.name+" over "+string(held), func(t *testing.T) {
				t.Parallel()
				eng, _, nodeID, _ := keeperFixture(t)
				for _, k := range domain.Keepers {
					holdAt(t, eng, nodeID, k, held, at.Add(-time.Hour), "Pat")
				}
				testutil.MustNoErr(t, processes.RestartKeepers(eng.db.DB, nodeID, at, tc.restart...), "restart")
				for _, k := range domain.Keepers {
					want := domain.HoldNone
					if k == tc.stillOn {
						want = held
					}
					for name, st := range keeperRow(t, eng, nodeID, k) {
						if st.Held != want {
							t.Errorf("%s: %s holds %q, want %q", name, k, st.Held, want)
						}
						if k == domain.KeeperAutoReorder && st.RestartedAt.Equal(at) != tc.restamps {
							t.Errorf("%s: auto-reorder restarted at %v, want stamped %v", name, st.RestartedAt, tc.restamps)
						}
					}
				}
			})
		}
	}
	t.Run("a position with no row", func(t *testing.T) {
		t.Parallel()
		eng, _, nodeID, _ := keeperFixture(t)
		testutil.MustNoErr(t, processes.RestartKeepers(eng.db.DB, nodeID, at, domain.Keepers...), "restart")
		var n int
		testutil.MustNoErr(t, eng.db.QueryRow(`SELECT COUNT(*) FROM keeper_states WHERE process_node_id = ? AND held = ''`,
			nodeID).Scan(&n), "count the rows")
		if n != 2 {
			t.Errorf("a restart at a position with no row left %d running rows, want 2", n)
		}
	})
}

// TestLevelSweep_AHeldPositionIsNotAskedFor: a breached, armed position with
// nothing coming is asked for every pass (TestLevelSweep_ReasksAfterTerminalButNotOnTopOfTheReask)
// unless its auto-reorder holds, or its line's switch is off. A retry past
// KeeperRetry no longer holds, and the sweep asks; a person's hold has no
// timer. A hold on the keep-staged keeper does not hold the ask.
func TestLevelSweep_AHeldPositionIsNotAskedFor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		keeper  domain.Keeper
		kind    domain.KeeperHold
		ago     time.Duration
		lineOff bool
		asks    bool
	}{
		{name: "a retry a minute ago", kind: domain.HoldRetry, ago: time.Minute},
		{name: "a retry past its time", kind: domain.HoldRetry, ago: domain.KeeperRetry + time.Minute, asks: true},
		{name: "idle", kind: domain.HoldIdle, ago: 48 * time.Hour},
		{name: "a person's hold a week ago", kind: domain.HoldPerson, ago: 7 * 24 * time.Hour},
		{name: "the line switched off", lineOff: true},
		{name: "keep-staged held by a person", keeper: domain.KeeperKeepStaged, kind: domain.HoldPerson, asks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, claimID := keeperFixture(t)
			setLevel(t, db, nodeID, claimID, 0)
			keeper := tc.keeper
			if keeper == "" {
				keeper = domain.KeeperAutoReorder
			}
			if tc.kind != "" {
				holdAt(t, eng, nodeID, keeper, tc.kind, eng.reconcilerClock().Now().Add(-tc.ago), "fixture")
			}
			if tc.lineOff {
				node, err := db.GetProcessNode(nodeID)
				testutil.MustNoErr(t, err, "read the node")
				testutil.MustNoErr(t, processes.FlipAutoReorder(db.DB, node.ProcessID, false, "LINE-OPS",
					domain.FlipFromProcesses, time.Now()), "switch the line off")
			}

			eng.sweepCellLevels()
			want := 0
			if tc.asks {
				want = 1
			}
			if got := countOrders(t, db); got != want {
				t.Fatalf("a breached, armed position (%s): %d orders after a sweep, want %d", tc.name, got, want)
			}
		})
	}
}

// TestBuildView_AHeldPositionShowsItsChip: the tile of an armed position
// carries the kind and the decider's sentence; it carries neither when nothing
// holds, or when the retry has run out.
func TestBuildView_AHeldPositionShowsItsChip(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		kind domain.KeeperHold
		ago  time.Duration
		want domain.KeeperHold
	}{
		{name: "nothing held"},
		{name: "a retry", kind: domain.HoldRetry, ago: time.Minute, want: domain.HoldRetry},
		{name: "a retry run out", kind: domain.HoldRetry, ago: domain.KeeperRetry},
		{name: "idle", kind: domain.HoldIdle, want: domain.HoldIdle},
		{name: "a person's", kind: domain.HoldPerson, want: domain.HoldPerson},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, _ := keeperFixture(t)
			node, err := db.GetProcessNode(nodeID)
			testutil.MustNoErr(t, err, "read the node")
			sid, err := db.CreateOperatorStation(stations.Input{ProcessID: node.ProcessID, Name: "KEEPER-STATION"})
			testutil.MustNoErr(t, err, "create station")
			_, err = db.DB.Exec(`UPDATE process_nodes SET operator_station_id=? WHERE id=?`, sid, nodeID)
			testutil.MustNoErr(t, err, "seat the node on the station")
			processes.BumpNodeGeneration()
			if tc.kind != "" {
				holdAt(t, eng, nodeID, domain.KeeperAutoReorder, tc.kind, time.Now().Add(-tc.ago), "Core")
			}

			view, err := eng.stationService.BuildView(context.Background(), sid)
			testutil.MustNoErr(t, err, "build the view")
			if len(view.Nodes) != 1 {
				t.Fatalf("nodes = %d, want 1", len(view.Nodes))
			}
			tile := view.Nodes[0]
			if tile.AutoReorderHold != tc.want || (tile.AutoReorderNote != "") != (tc.want != "") {
				t.Fatalf("tile hold = %q, note %q; want hold %q", tile.AutoReorderHold, tile.AutoReorderNote, tc.want)
			}
			held := domain.AutoReorderHeld(tile.ActiveClaim, nil, tile.Runtime, time.Now())
			if want := held.Sentence + " " + domain.ReorderPointNote(tile.ActiveClaim); held.Holds() && tile.AutoReorderNote != want {
				t.Errorf("tile note %q, want the decider's reason and the reorder point, %q", tile.AutoReorderNote, want)
			}
		})
	}
}
