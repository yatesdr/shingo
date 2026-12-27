//go:build docker

package service

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/stationlog"
)

// The placements (bin_placements): the row a move writes in its own
// transaction where it leaves or reaches a node a station claims, with that
// station's era and applied row as the move read them under its shared lock,
// and the lock order between a move and a page apply (store.LockMovesTx,
// store.LockStationForApplyTx).

// placementRow is one bin_placements row as these pins read it: 0 or "" for a
// NULL node or station, -1 for a NULL era or applied row.
type placementRow struct {
	Seq                    int64
	Bin                    int64
	Source                 string
	From, To               int64
	FromStation, ToStation string
	FromEra, FromApplied   int64
	ToEra, ToApplied       int64
}

// placementsOf is binID's placements, in stamp order.
func placementsOf(t *testing.T, db *store.DB, binID int64) []placementRow {
	t.Helper()
	rows, err := db.Query(`SELECT seq, bin_id, source, COALESCE(from_node_id, 0), COALESCE(to_node_id, 0),
		COALESCE(from_station_uid, ''), COALESCE(to_station_uid, ''), COALESCE(from_era, -1),
		COALESCE(from_applied, -1), COALESCE(to_era, -1), COALESCE(to_applied, -1)
		FROM bin_placements WHERE bin_id = $1 ORDER BY seq`, binID)
	testutil.MustNoErr(t, err, "read the placements")
	defer rows.Close()
	out := []placementRow{}
	for rows.Next() {
		var p placementRow
		testutil.MustNoErr(t, rows.Scan(&p.Seq, &p.Bin, &p.Source, &p.From, &p.To, &p.FromStation, &p.ToStation,
			&p.FromEra, &p.FromApplied, &p.ToEra, &p.ToApplied), "scan a placement")
		out = append(out, p)
	}
	testutil.MustNoErr(t, rows.Err(), "read the placements")
	return out
}

// setApplied records station's era and applied row as a page apply does:
// the row locked for update first, then written.
func setApplied(t *testing.T, db *store.DB, station string, era, applied int64) {
	t.Helper()
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin the page")
	defer tx.Rollback()
	a, err := store.LockStationForApplyTx(tx, station)
	testutil.MustNoErr(t, err, "lock the station's applied row")
	a.Era, a.Applied = era, applied
	testutil.MustNoErr(t, store.SetStationAppliedTx(tx, a), "record the page")
	testutil.MustNoErr(t, tx.Commit(), "commit the page")
}

// placedBinAt is a bin standing at node, read back, so a move's checks see
// where it is.
func placedBinAt(t *testing.T, db *store.DB, binID int64) *bins.Bin {
	t.Helper()
	b, err := db.GetBin(binID)
	testutil.MustNoErr(t, err, "read the bin")
	return b
}

// waitBlockedOn waits until some backend waits on the backend pid holds, and
// fails after five seconds.
func waitBlockedOn(t *testing.T, db *store.DB, pid int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting), "who waits")
		if waiting > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never waited", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPlacement_ALiftAndARetireArePlacementsAtTheNodeLeft: a lift off a seat a
// station claims and a retire there each write one placement in their own
// transaction, from the seat (to _TRANSIT; to no node), stamped with the stamp
// the word carries, naming the station with the era and applied row its page
// apply last recorded (3 and 41, then 3 and 42: values no default gives).
func TestPlacement_ALiftAndARetireArePlacementsAtTheNodeLeft(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-placed.line"
	seat := ownedSeat(t, db, "PLACED-SEAT", station)
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "the transit node")

	setApplied(t, db, station, 3, 41)
	lifted := createTestBin(t, db, seat.ID, "BIN-PLACED-LIFT", "PART-A", 20)
	l, err := binSvc.Lift(lifted.ID, PickupNotice{})
	testutil.MustNoErr(t, err, "the lift")
	want := []placementRow{{Seq: l.PlacedSeq, Bin: lifted.ID, Source: "lift", From: seat.ID, To: transit.ID,
		FromStation: station, FromEra: 3, FromApplied: 41, ToEra: -1, ToApplied: -1}}
	if got := placementsOf(t, db, lifted.ID); !l.Moved || !reflect.DeepEqual(got, want) {
		t.Errorf("the lift's placements = %+v, want %+v", got, want)
	}

	setApplied(t, db, station, 3, 42)
	retired := createTestBin(t, db, seat.ID, "BIN-PLACED-RETIRE", "PART-A", 20)
	_, err = binSvc.Retire(retired.ID)
	testutil.MustNoErr(t, err, "the retire")
	got := placementsOf(t, db, retired.ID)
	want = []placementRow{{Bin: retired.ID, Source: "retire", From: seat.ID, FromStation: station, FromEra: 3,
		FromApplied: 42, ToEra: -1, ToApplied: -1}}
	if len(got) == 1 {
		if got[0].Seq <= l.PlacedSeq {
			t.Errorf("the retire's stamp %d is not after the lift's %d", got[0].Seq, l.PlacedSeq)
		}
		want[0].Seq = got[0].Seq
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the retire's placements = %+v, want %+v", got, want)
	}
}

// TestPlacement_AnArrivalAtANodeHoldingAnotherCartEndsThatCartsStay: cart B
// stands at a seat by a hand move's placement; cart C's arrival there evicts B
// (the ghost eviction, which writes no placement of its own) and writes C's
// placement, so the seat's latest placement (store.NodePlacedAt) names C at a
// stamp after B's: B's stay at the seat ended there.
func TestPlacement_AnArrivalAtANodeHoldingAnotherCartEndsThatCartsStay(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-stay.line"
	seat := ownedSeat(t, db, "STAY-SEAT", station)
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "the transit node")

	b := createTestBin(t, db, sd.StorageNode.ID, "BIN-STAY-B", "PART-A", 20)
	_, err = binSvc.MoveByHand(placedBinAt(t, db, b.ID), seat.ID)
	testutil.MustNoErr(t, err, "B set down at the seat by hand")
	bAt := placementsOf(t, db, b.ID)
	if len(bAt) != 1 || bAt[0].To != seat.ID || bAt[0].Source != "hand_move" {
		t.Fatalf("B's placements = %+v, want one hand move onto the seat %d", bAt, seat.ID)
	}

	c := createTestBin(t, db, sd.StorageNode.ID, "BIN-STAY-C", "PART-A", 30)
	order := createTestOrder(t, db, seat.ID)
	claimBinForTest(t, db, c.ID, order.ID)
	_, err = binSvc.Lift(c.ID, PickupNotice{Station: station, OrderID: order.ID})
	testutil.MustNoErr(t, err, "C lifted")
	evicted, err := binSvc.ApplyMultiBinArrival(order.ID, []orders.BinArrivalInstruction{{BinID: c.ID, ToNodeID: seat.ID}})
	testutil.MustNoErr(t, err, "C arrives at the seat")
	if !slices.Contains(evicted, b.ID) {
		t.Fatalf("C's arrival evicted %v, want B (%d): the pin needs B standing there", evicted, b.ID)
	}
	cAt := placementsOf(t, db, c.ID)
	if len(cAt) != 1 || cAt[0].Source != "arrival" || cAt[0].From != transit.ID || cAt[0].To != seat.ID ||
		cAt[0].ToStation != station || cAt[0].Seq <= bAt[0].Seq {
		t.Fatalf("C's placements = %+v, want one arrival from _TRANSIT onto the seat, naming %s, after B's %d",
			cAt, station, bAt[0].Seq)
	}
	if got := placementsOf(t, db, b.ID); !reflect.DeepEqual(got, bAt) {
		t.Errorf("B's placements after its eviction = %+v, want %+v: the eviction writes none", got, bAt)
	}
	at, err := store.NodePlacedAt(db.DB, seat.ID)
	testutil.MustNoErr(t, err, "the seat's latest placement")
	if want := (store.NodePlaced{Seq: cAt[0].Seq, BinID: c.ID}); at != want {
		t.Errorf("the seat's latest placement = %+v, want %+v: B's stay did not end at C's arrival", at, want)
	}
}

// TestPlacement_AMoveBetweenUnclaimedNodesDrawsAStampAndWritesNoRow: a move
// between two nodes no station claims draws its stamp (the arrival's RETURNING,
// helpers.ArrivalReturningSQL) and writes no placement, so the placements'
// stamps have gaps by design.
func TestPlacement_AMoveBetweenUnclaimedNodesDrawsAStampAndWritesNoRow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	other := unclaimedSeat(t, db, "UNPLACED-2")
	b := createTestBin(t, db, sd.StorageNode.ID, "BIN-UNPLACED", "PART-A", 20)
	drawn := func() int64 {
		var n int64
		testutil.MustNoErr(t, db.QueryRow(`SELECT CASE WHEN is_called THEN last_value ELSE 0 END
			FROM bin_placement_seq`).Scan(&n), "the stamp sequence")
		return n
	}
	before := drawn()
	_, err := binSvc.Move(placedBinAt(t, db, b.ID), other.ID)
	testutil.MustNoErr(t, err, "the move")
	if after := drawn(); after != before+1 {
		t.Errorf("the move took the stamp sequence from %d to %d, want one stamp drawn", before, after)
	}
	if got := placementsOf(t, db, b.ID); len(got) != 0 {
		t.Errorf("a move between unclaimed nodes wrote placements %+v, want none", got)
	}
}

// TestPlacement_ANodeSeveralStationsClaimReadsSeveralNotNone is the shape a
// reader of a placement's stations relies on (K7 reads *_station_uid), each
// side one of three: the one station claiming the node (its uid, several
// false), several (a double claim made before one node, one station: no uid,
// several true), none (no uid, several false). One cart moved from the storage
// node to a seat one station claims, to a seat two claim, to a node none does.
func TestPlacement_ANodeSeveralStationsClaimReadsSeveralNotNone(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const one, other = "edge-shape-a.line", "edge-shape-b.line"
	mine, shared := ownedSeat(t, db, "SHAPE-ONE", one), ownedSeat(t, db, "SHAPE-TWO", one)
	claimSeatBeforeOneStation(t, db, "PROC-SHAPE-TWO-B", other, shared.Name)
	nobody := unclaimedSeat(t, db, "SHAPE-NONE")
	b := createTestBin(t, db, sd.StorageNode.ID, "BIN-SHAPE", "PART-A", 20)
	for _, n := range []*nodes.Node{mine, shared, nobody} {
		_, err := binSvc.Move(placedBinAt(t, db, b.ID), n.ID)
		testutil.MustNoErr(t, err, "move to "+n.Name)
	}
	rows, err := db.Query(`SELECT COALESCE(from_station_uid, '-') || ' ' || from_claimed_by_several || ' > ' ||
		COALESCE(to_station_uid, '-') || ' ' || to_claimed_by_several FROM bin_placements WHERE bin_id = $1 ORDER BY seq`, b.ID)
	testutil.MustNoErr(t, err, "read the placements' sides")
	defer rows.Close()
	var got []string
	for rows.Next() {
		var side string
		testutil.MustNoErr(t, rows.Scan(&side), "scan a placement's sides")
		got = append(got, side)
	}
	testutil.MustNoErr(t, rows.Err(), "read the placements' sides")
	want := []string{"- false > " + one + " false", one + " false > - true", "- true > - false"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the placements' sides (station several) = %q, want %q: a node several stations claim must not read as none",
			got, want)
	}
}

// TestMoveByHand_ACartAnotherMoveTookElsewhereIsNotToldAlreadyThere: a hand
// move whose re-checked UPDATE misses twice (the cart moved, was re-read, and
// moved again or was retired before the second write) is refused with where
// the cart now is and "try again", or that it was retired, never "already at
// node": the move was not done. The other writes commit while the hand move
// waits on a station's applied row, which a page apply holds (a write that
// waited on the cart's row would keep it locked, and no second miss could
// follow). A move to where the cart stands is still "already at node".
func TestMoveByHand_ACartAnotherMoveTookElsewhereIsNotToldAlreadyThere(t *testing.T) {
	t.Parallel()
	for _, retire := range []bool{false, true} {
		t.Run(map[bool]string{false: "moved on", true: "retired"}[retire], func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			testdb.SetupStandardData(t, db)
			binSvc := NewBinService(db, announcingService(db))
			const atA, atX = "edge-race-a.line", "edge-race-x.line"
			a, x := ownedSeat(t, db, "RACE-A", atA), ownedSeat(t, db, "RACE-X", atX)
			y, dest := unclaimedSeat(t, db, "RACE-Y"), unclaimedSeat(t, db, "RACE-DEST")
			setApplied(t, db, atA, 0, 0)
			setApplied(t, db, atX, 0, 0)
			b := createTestBin(t, db, a.ID, "BIN-RACE", "PART-A", 20)
			read := placedBinAt(t, db, b.ID) // the page's read: at RACE-A

			pageApply := func(station string) (*sql.Tx, int) {
				tx, err := db.Begin()
				testutil.MustNoErr(t, err, "begin a page apply")
				t.Cleanup(func() { _ = tx.Rollback() })
				_, err = store.LockStationForApplyTx(tx, station)
				testutil.MustNoErr(t, err, "the page apply's lock")
				var pid int
				testutil.MustNoErr(t, tx.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid), "the page apply's backend")
				return tx, pid
			}
			moveTo := func(n *nodes.Node) {
				_, err := db.Exec(`UPDATE bins SET node_id = $1 WHERE id = $2`, n.ID, b.ID)
				testutil.MustNoErr(t, err, "another move to "+n.Name)
			}
			applyA, pidA := pageApply(atA) // the hand move reads RACE-A, then waits here
			done := make(chan error, 1)
			go func() { _, err := binSvc.MoveByHand(read, dest.ID); done <- err }()
			waitBlockedOn(t, db, pidA, "the hand move's read")
			moveTo(x)                      // its first write will miss
			applyX, pidX := pageApply(atX) // its re-read reads RACE-X, then waits here
			testutil.MustNoErr(t, applyA.Rollback(), "end the first page apply")
			waitBlockedOn(t, db, pidX, "the hand move's re-read")
			want := fmt.Sprintf("bin %d was not moved: another move took it to %s first; try again", b.ID, y.Name)
			if retire { // its second write will miss
				// Retire's write (RetireBin would wait on RACE-X's applied row too).
				_, err := db.Exec(`UPDATE bins SET status = 'retired', node_id = NULL WHERE id = $1`, b.ID)
				testutil.MustNoErr(t, err, "retire the cart")
				want = fmt.Sprintf("bin %d was not moved: it was retired first", b.ID)
			} else {
				moveTo(y)
			}
			testutil.MustNoErr(t, applyX.Rollback(), "end the second page apply")

			if err := <-done; err == nil || err.Error() != want {
				t.Errorf("the hand move that lost two races answered %v, want %q", err, want)
			}
			if got := placementsOf(t, db, b.ID); len(got) != 0 {
				t.Errorf("the refused hand move wrote placements %+v, want none", got)
			}
			if retire {
				return
			}
			if at := placedBinAt(t, db, b.ID); at.NodeID == nil || *at.NodeID != y.ID {
				t.Errorf("the cart stands at %v, want %s (%d), where the move that beat it left it", at.NodeID, y.Name, y.ID)
			}
			// The true case keeps its words: the cart is where the move asks.
			// (The service refuses an occupied node first: this is the store's door.)
			err := db.MoveBinByHandAnnounced(b.ID, y.ID, false, false, store.PlacedByHandMove, nil)
			if want := fmt.Sprintf("bin %d is already at node %d", b.ID, y.ID); err == nil || err.Error() != want {
				t.Errorf("a hand move to where the cart stands answered %v, want %q", err, want)
			}
		})
	}
}

// TestMoveByHand_ACartDeletedFirstIsNotToldAlreadyThere: a hand move whose read
// finds no bin (deleted since the page read it) says so, never "already at
// node": the move was not done. (The service reads the bin first, so this is
// the store's door.)
func TestMoveByHand_ACartDeletedFirstIsNotToldAlreadyThere(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	from, dest := unclaimedSeat(t, db, "GONE-FROM"), unclaimedSeat(t, db, "GONE-DEST")
	b := createTestBin(t, db, from.ID, "BIN-GONE", "PART-A", 20)
	testutil.MustNoErr(t, db.DeleteBin(b.ID), "delete the cart")
	err := db.MoveBinByHandAnnounced(b.ID, dest.ID, false, false, store.PlacedByHandMove, nil)
	if want := fmt.Sprintf("bin %d was not moved: it was deleted first", b.ID); err == nil || err.Error() != want {
		t.Errorf("a hand move of a deleted cart answered %v, want %q", err, want)
	}
}

// pageApplyCharging is a page apply that charges a cart: row first of era 1
// through the real apply (store.DB.ApplyLogPage, which locks the station's
// applied row for update first), with one part charged to the bin last in the
// same transaction, as a counting apply would. A page not stored is an error.
func pageApplyCharging(db *store.DB, station string, binID, first int64) error {
	page := stationlog.DecodePage(station, protocol.LogPage{Era: 1, First: first, Rows: []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"id":%d,"kind":"reading","body":{"delta":1}}`, first))}})
	res, err := db.ApplyLogPage(page, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE bins SET uop_remaining = uop_remaining - 1 WHERE id = $1`, binID); err != nil {
			return fmt.Errorf("charge the bin: %w", err)
		}
		return nil
	})
	if err == nil && res.Outcome != stationlog.Stored {
		err = fmt.Errorf("the page at row %d was %s at applied row %d", first, res.Outcome, res.Applied)
	}
	return err
}

// TestPlacement_APageJudgedWhileAMoveCommitsSeesItOrIsJudgedAfterIt: a page
// apply and a lift off the station's seat, driven from two transactions in
// both orders. The lift holds the station's row shared until it commits, so a
// page apply waiting on it reads the lift's placement once it gets the row; a
// page apply holding the row first makes the lift wait, and the lift's
// placement records the applied row the page left. Never neither: a page that
// misses the placement is always one the placement records.
func TestPlacement_APageJudgedWhileAMoveCommitsSeesItOrIsJudgedAfterIt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	const station = "edge-page.line"
	seat := ownedSeat(t, db, "PAGE-SEAT", station)
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "the transit node")
	setApplied(t, db, station, 1, 10)
	seen := func(q interface {
		Query(string, ...any) (*sql.Rows, error)
	}) []int64 {
		rows, err := q.Query(`SELECT seq FROM bin_placements WHERE from_station_uid = $1 OR to_station_uid = $1
			ORDER BY seq`, station)
		testutil.MustNoErr(t, err, "the page reads the placements")
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var s int64
			testutil.MustNoErr(t, rows.Scan(&s), "scan")
			out = append(out, s)
		}
		return out
	}

	t.Run("the move holds the row first", func(t *testing.T) {
		bin := createTestBin(t, db, seat.ID, "BIN-PAGE-1", "PART-A", 20)
		move, err := db.Begin()
		testutil.MustNoErr(t, err, "begin the move")
		defer move.Rollback()
		var pid int
		testutil.MustNoErr(t, move.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid), "the move's backend")
		l, err := db.LiftBinToTransitTx(move, bin.ID, transit.ID, time.Now().UTC())
		testutil.MustNoErr(t, err, "the lift")
		type judged struct {
			seen []int64
			err  error
		}
		done := make(chan judged, 1)
		go func() {
			page, err := db.Begin()
			if err != nil {
				done <- judged{err: err}
				return
			}
			defer page.Rollback()
			a, err := store.LockStationForApplyTx(page, station)
			if err != nil {
				done <- judged{err: err}
				return
			}
			s := seen(page)
			a.Applied++
			if err := store.SetStationAppliedTx(page, a); err != nil {
				done <- judged{err: err}
				return
			}
			done <- judged{seen: s, err: page.Commit()}
		}()
		waitBlockedOn(t, db, pid, "the page apply")
		testutil.MustNoErr(t, move.Commit(), "commit the move")
		j := <-done
		testutil.MustNoErr(t, j.err, "the page apply")
		if !slices.Contains(j.seen, l.PlacedSeq) {
			t.Errorf("the page judged after the move committed saw placements %v, want the lift's %d", j.seen, l.PlacedSeq)
		}
	})

	t.Run("the page holds the row first", func(t *testing.T) {
		bin := createTestBin(t, db, seat.ID, "BIN-PAGE-2", "PART-A", 20)
		page, err := db.Begin()
		testutil.MustNoErr(t, err, "begin the page")
		defer page.Rollback()
		var pid int
		testutil.MustNoErr(t, page.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid), "the page's backend")
		a, err := store.LockStationForApplyTx(page, station)
		testutil.MustNoErr(t, err, "lock the station's applied row")
		type lifted struct {
			l   bins.Lift
			err error
		}
		done := make(chan lifted, 1)
		go func() {
			move, err := db.Begin()
			if err != nil {
				done <- lifted{err: err}
				return
			}
			defer move.Rollback()
			l, err := db.LiftBinToTransitTx(move, bin.ID, transit.ID, time.Now().UTC())
			if err != nil {
				done <- lifted{err: err}
				return
			}
			done <- lifted{l: l, err: move.Commit()}
		}()
		waitBlockedOn(t, db, pid, "the lift")
		before := seen(page)
		a.Applied++
		testutil.MustNoErr(t, store.SetStationAppliedTx(page, a), "record the page")
		testutil.MustNoErr(t, page.Commit(), "commit the page")
		m := <-done
		testutil.MustNoErr(t, m.err, "the lift")
		got := placementsOf(t, db, bin.ID)
		if slices.Contains(before, m.l.PlacedSeq) || len(got) != 1 || got[0].FromApplied != a.Applied {
			t.Errorf("the page saw %v; the lift's placements = %+v: want the lift's %d unseen by the page and "+
				"recording the page's applied row %d", before, got, m.l.PlacedSeq, a.Applied)
		}
	})
}

// TestPlacement_ALiftAndAPageApplyNeverDeadlockAndNeverLoseTheMove: a lift
// off the station's seat and a page apply that charges the lifted cart
// (pageApplyCharging), started together 500 times. Neither errs (a deadlock
// aborts one), the cart is at _TRANSIT with the lift's placement each time,
// recording the applied row the page left or the one before it, every charge
// landed, and Core holds all 500 rows.
func TestPlacement_ALiftAndAPageApplyNeverDeadlockAndNeverLoseTheMove(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-race.line"
	const rounds = 500
	seat := ownedSeat(t, db, "RACE-SEAT", station)
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "the transit node")
	bin := createTestBin(t, db, seat.ID, "BIN-RACE", "PART-A", rounds+10)
	setApplied(t, db, station, 1, 0)
	for i := range rounds {
		if i > 0 {
			_, err := binSvc.ApplyMultiBinArrival(0, []orders.BinArrivalInstruction{{BinID: bin.ID, ToNodeID: seat.ID}})
			testutil.MustNoErr(t, err, "the cart set back on the seat")
		}
		var (
			wg      sync.WaitGroup
			l       bins.Lift
			liftErr error
			pageErr error
		)
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			l, liftErr = binSvc.Lift(bin.ID, PickupNotice{Station: station})
		}()
		go func() {
			defer wg.Done()
			<-start
			pageErr = pageApplyCharging(db, station, bin.ID, int64(i)+1)
		}()
		close(start)
		wg.Wait()
		if liftErr != nil || pageErr != nil {
			t.Fatalf("round %d: the lift: %v; the page apply: %v", i, liftErr, pageErr)
		}
		got := placementsOf(t, db, bin.ID)
		last := got[len(got)-1]
		at := placedBinAt(t, db, bin.ID)
		if !l.Moved || at.NodeID == nil || *at.NodeID != transit.ID || last.Seq != l.PlacedSeq || last.Source != "lift" ||
			(last.FromApplied != int64(i) && last.FromApplied != int64(i+1)) {
			t.Fatalf("round %d: the cart at %v, the latest placement %+v, the lift %+v: want the cart at _TRANSIT "+
				"(%d) and the lift's placement recording applied row %d or %d", i, at.NodeID, last, l, transit.ID, i, i+1)
		}
	}
	if left := binRemaining(t, db, bin.ID); left != 10 {
		t.Errorf("after %d charges the cart holds %d, want 10: a charge was lost", rounds, left)
	}
	var held int
	testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM station_log WHERE station_uid = $1 AND era = 1`, station).Scan(&held),
		"the rows Core holds")
	if held != rounds {
		t.Errorf("after %d pages Core holds %d rows, want %d", rounds, held, rounds)
	}
}

// TestPlacement_RetentionKeepsTheLatestOfEveryCartAndAtEveryNode: cart X goes
// storage, A, B, A, B and cart Y storage, C, all at seats one station claims;
// the rows are aged 200, 91, 89, 200 days (X) and 200 days (Y). A 90-day purge
// (store.DB.PurgeOldPlacements) deletes X's first two, each followed by a later
// row of X and at each of its nodes; it keeps X's third (89 days), X's last
// (the latest of X, A and B) and Y's (the latest of Y, C and storage).
func TestPlacement_RetentionKeepsTheLatestOfEveryCartAndAtEveryNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-keep.line"
	seats := map[string]*nodes.Node{}
	for _, n := range []string{"A", "B", "C"} {
		seats[n] = ownedSeat(t, db, "KEEP-"+n, station)
	}
	moveTo := func(binID int64, node string) int64 {
		t.Helper()
		_, err := binSvc.Move(placedBinAt(t, db, binID), seats[node].ID)
		testutil.MustNoErr(t, err, "move to "+node)
		got := placementsOf(t, db, binID)
		return got[len(got)-1].Seq
	}
	x := createTestBin(t, db, sd.StorageNode.ID, "BIN-KEEP-X", "PART-A", 20)
	y := createTestBin(t, db, sd.StorageNode.ID, "BIN-KEEP-Y", "PART-A", 20)
	x1, x2, x3, x4 := moveTo(x.ID, "A"), moveTo(x.ID, "B"), moveTo(x.ID, "A"), moveTo(x.ID, "B")
	y1 := moveTo(y.ID, "C")
	now := time.Now().UTC()
	for seq, days := range map[int64]int{x1: 200, x2: 91, x3: 89, x4: 200, y1: 200} {
		_, err := db.Exec(`UPDATE bin_placements SET placed_at = $2 WHERE seq = $1`, seq, now.AddDate(0, 0, -days))
		testutil.MustNoErr(t, err, "age a placement")
	}
	purged, err := db.PurgeOldPlacements(90, now)
	testutil.MustNoErr(t, err, "the purge")
	var kept []int64
	for _, b := range []int64{x.ID, y.ID} {
		for _, p := range placementsOf(t, db, b) {
			kept = append(kept, p.Seq)
		}
	}
	if want := []int64{x3, x4, y1}; purged != 2 || !reflect.DeepEqual(kept, want) {
		t.Errorf("the purge deleted %d and kept %v, want 2 deleted (%d, %d) and %v kept", purged, kept, x1, x2, want)
	}
}

// TestFold_ACountAtCoreMidStayKeepsTheStrokesAfterIt: cart A is set down by
// hand at a seat station S claims (S's log at era 1); two strokes charge it
// (rows 1-2), a person counts it at Core, 50, with S applied to row 2, and two
// more strokes charge it (rows 3-4). The count is anchored at S's row 2, so A
// folds to 48. An Edge count of 40 asked at S's row 3 is anchored there, and
// A folds to 39.
func TestFold_ACountAtCoreMidStayKeepsTheStrokesAfterIt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-fold.line"
	seat := ownedSeat(t, db, "FOLD-SEAT", station)
	setApplied(t, db, station, 1, 0)
	a := createTestBin(t, db, sd.StorageNode.ID, "BIN-FOLD-A", "PART-A", 20)
	_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
	testutil.MustNoErr(t, err, "A set down at the seat by hand")
	landed := placementsOf(t, db, a.ID)[0].Seq
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true, Count: 20}
	strokes := func(first int64) {
		t.Helper()
		p := protocol.LogPage{Era: 1, First: first}
		for id := first; id < first+2; id++ {
			body, err := json.Marshal(map[string]any{"seat": 1, "node": seat.Name, "rule": protocol.CountRuleVersion,
				"in": in, "out": protocol.Stroke(in), "cart": a.ID, "told": landed})
			testutil.MustNoErr(t, err, "a draw")
			row, err := json.Marshal(protocol.LogRow{ID: id, Kind: "draw", Body: body})
			testutil.MustNoErr(t, err, "a row")
			p.Rows = append(p.Rows, row)
		}
		res, err := db.ApplyLogPage(stationlog.DecodePage(station, p), nil)
		testutil.MustNoErr(t, err, "apply the strokes")
		if res.Outcome != stationlog.Stored {
			t.Fatalf("the page at row %d: %+v, want stored", first, res)
		}
	}
	strokes(1)
	_, err = binSvc.RecordCount(placedBinAt(t, db, a.ID), 50, "counter")
	testutil.MustNoErr(t, err, "the count at Core")
	strokes(3)
	f, err := stationlog.Fold(db.DB, a.ID)
	testutil.MustNoErr(t, err, "fold A")
	if f.Count != 48 || f.From.Station != station || f.From.Era != 1 || f.From.Anchor != 2 || f.From.Edge {
		t.Fatalf("A folds to %+v, want 48 from the count at Core anchored at %s's row 2", f, station)
	}
	_, err = binSvc.RecordCountAtLogRow(placedBinAt(t, db, a.ID), 40, "edge-operator",
		&LogAnchor{Station: station, Era: 1, ID: 3}, nil)
	testutil.MustNoErr(t, err, "the Edge's count")
	f, err = stationlog.Fold(db.DB, a.ID)
	testutil.MustNoErr(t, err, "fold A again")
	if f.Count != 39 || f.From.Anchor != 3 || !f.From.Edge || f.Rows != 1 {
		t.Errorf("A folds to %+v, want 39 from the Edge's count at row 3 and the one stroke after it", f)
	}
}

// TestCorrection_ANodeWithTwoSeatsIsListedNotHeld: a count at Core of a cart
// set down at a seat its station claims (the station's log at era 1, applied
// to row 7) is kept as a count correction for that seat as of row 7, held;
// where two of the station's processes claim the node (two seats there) it is
// listed, never to be sent: Core cannot say which seat it is about.
func TestCorrection_ANodeWithTwoSeatsIsListedNotHeld(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	for _, c := range []struct {
		name, station, state string
		seats                int
	}{{"SEATS-ONE", "edge-seats-one.line", "held", 1}, {"SEATS-TWO", "edge-seats-two.line", "listed", 2}} {
		seat := ownedSeat(t, db, c.name, c.station)
		if c.seats == 2 {
			claimSeat(t, db, "PROC-"+c.name+"-B", c.station, seat.Name)
		}
		setApplied(t, db, c.station, 1, 7)
		a := createTestBin(t, db, sd.StorageNode.ID, "BIN-"+c.name, "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, "the cart set down at the seat")
		_, err = binSvc.RecordCount(placedBinAt(t, db, a.ID), 12, "counter")
		testutil.MustNoErr(t, err, "the count at Core")
		var got []string
		r, err := db.Query(`SELECT kind || '|' || node || '|' || cart || '|' || count || '|' || as_of_era || '|' ||
			as_of || '|' || state FROM station_log_corrections WHERE station_uid = $1 ORDER BY id`, c.station)
		testutil.MustNoErr(t, err, "read the corrections")
		for r.Next() {
			var s string
			testutil.MustNoErr(t, r.Scan(&s), "scan a correction")
			got = append(got, s)
		}
		testutil.MustNoErr(t, r.Err(), "read the corrections")
		r.Close()
		if want := []string{fmt.Sprintf("count|%s|%d|12|1|7|%s", seat.Name, a.ID, c.state)}; !reflect.DeepEqual(got, want) {
			t.Errorf("%d seat(s) at the node: the corrections are %q, want %q", c.seats, got, want)
		}
	}
}

// TestCorrection_ASecondCountAtCoreAtOneRowMovesTheUnsentOne: a cart set down
// at a seat its station claims (the station's log at era 1, applied to row 7)
// is counted at Core, 12, then 15, before the station's log moves on: its one
// count correction, unsent, moves to 15 as of row 7, so the station is told
// the later count (helpers.WriteCorrectionTx).
func TestCorrection_ASecondCountAtCoreAtOneRowMovesTheUnsentOne(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-recount.line"
	seat := ownedSeat(t, db, "RECOUNT-SEAT", station)
	setApplied(t, db, station, 1, 7)
	a := createTestBin(t, db, sd.StorageNode.ID, "BIN-RECOUNT", "PART-A", 20)
	_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
	testutil.MustNoErr(t, err, "the cart set down at the seat")
	for _, n := range []int{12, 15} {
		_, err = binSvc.RecordCount(placedBinAt(t, db, a.ID), n, "counter")
		testutil.MustNoErr(t, err, "the count at Core")
	}
	due, err := db.DueLogCorrections(station)
	testutil.MustNoErr(t, err, "the corrections due")
	got := []string{}
	for _, c := range due {
		got = append(got, fmt.Sprintf("%s|%d|%d@%d|%d", c.Kind, c.Cart, *c.Count, c.AsOfEra, c.AsOf))
	}
	if want := []string{fmt.Sprintf("count|%d|15@1|7", a.ID)}; !reflect.DeepEqual(got, want) {
		t.Errorf("after two counts at Core at row 7: due %q, want the later count once %q", got, want)
	}
}

// logAt applies station's rows from first in era 1 through Core's page apply,
// one row per kind in kinds: a draw is a stroke charging cart one part at
// seat, at told stamp told; any other kind is a row of that kind naming the
// seat's node. A page not stored fails the test.
func logAt(t *testing.T, db *store.DB, station string, seat *nodes.Node, cart, told, first int64, kinds ...string) {
	t.Helper()
	rows := make([]stationRow, len(kinds))
	for i, kind := range kinds {
		rows[i] = stationRow{kind: kind}
	}
	res, err := db.ApplyLogPage(stationlog.DecodePage(station, logPageOf(t, seat, cart, told, first, rows)), nil)
	testutil.MustNoErr(t, err, "apply the rows")
	if res.Outcome != stationlog.Stored {
		t.Fatalf("the page at row %d: %+v, want stored", first, res)
	}
}

// stationRow is a row of a page logPageOf builds: its kind, as logAt's; a
// count row names count (nil for none), reason ("material_page" for none) and
// by ("" for none).
type stationRow struct {
	kind, reason, by string
	count            *int
}

// logPageOf is rows from first in era 1, as logAt writes them: a draw is a
// stroke charging cart one part at seat, at told stamp told; a count row is
// the Edge's count of the seat's cart, none (0) at a seat holding no cart
// (the Edge's materialCount); a RELEASE names cart, as the Edge's names the
// cart the press read; any other kind names the seat's node.
func logPageOf(t *testing.T, seat *nodes.Node, cart, told, first int64, rows []stationRow) protocol.LogPage {
	t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true, Count: 20}
	p := protocol.LogPage{Era: 1, First: first}
	for i, r := range rows {
		body := map[string]any{"node": seat.Name}
		switch r.kind {
		case stationlog.KindDraw:
			body = map[string]any{"seat": 1, "node": seat.Name, "rule": protocol.CountRuleVersion,
				"in": in, "out": protocol.Stroke(in), "cart": cart, "told": told}
		case stationlog.KindRelease:
			body = map[string]any{"seat": 1, "node": seat.Name, "cart": cart}
		case stationlog.KindCount:
			body = map[string]any{"seat": 1, "node": seat.Name, "reason": cmp.Or(r.reason, "material_page")}
			if cart > 0 {
				body["cart"] = cart
			}
			if r.count != nil {
				body["count"] = *r.count
			}
			if r.by != "" {
				body["by"] = r.by
			}
		}
		b, err := json.Marshal(body)
		testutil.MustNoErr(t, err, "a row's body")
		row, err := json.Marshal(protocol.LogRow{ID: first + int64(i), Kind: r.kind, Body: b})
		testutil.MustNoErr(t, err, "a row")
		p.Rows = append(p.Rows, row)
	}
	return p
}

// countedAt is logAt with each person's count among its rows declared at its
// row (DeclarePersonsCountTx), as HandleLogPage applies a page; it returns the
// apply's outcome.
func countedAt(t *testing.T, db *store.DB, station string, seat *nodes.Node, cart, told, first int64, rows ...stationRow) stationlog.Outcome {
	t.Helper()
	page := stationlog.DecodePage(station, logPageOf(t, seat, cart, told, first, rows))
	page.Persons = DeclarePersonsCountTx
	res, err := db.ApplyLogPage(page, nil)
	testutil.MustNoErr(t, err, "apply the counted rows")
	return res.Outcome
}

// TestRelease_AtItsLogRowTheCountStandsThereAndNothingBumps: a release from a
// station on the log sends no AsOf and names the RELEASE's row, row 3 of era
// 1; rows 1-2 and 4-5 are strokes charging cart A, set down at the seat by
// hand at 20, one part each. The count is declared at row 3 whether Core
// applied the rows before the release (ahead) or after it (behind), A's
// generation stays and nothing is announced. Ahead, a partial of 10 is
// written at 8, less the two strokes after the row Core already holds;
// behind, at 10. An emptied A (through the source-node fallback) is written
// the same way: at -2 ahead, at 0 behind. Each folds to its count less those
// two, each once, and once Core has both its stored count is that fold.
func TestRelease_AtItsLogRowTheCountStandsThereAndNothingBumps(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	for _, c := range []struct {
		name           string
		behind         bool
		fallback       bool
		count, written int
	}{
		{name: "ahead", count: 10, written: 8},
		{name: "behind", behind: true, count: 10, written: 10},
		{name: "empty", fallback: true, count: 0, written: -2},
		{name: "emptybehind", behind: true, fallback: true, count: 0, written: 0},
	} {
		station := "edge-atrow-" + c.name + ".line"
		seat := ownedSeat(t, db, "ATROW-"+strings.ToUpper(c.name), station)
		setApplied(t, db, station, 1, 0)
		a := createTestBin(t, db, sd.StorageNode.ID, "BIN-ATROW-"+strings.ToUpper(c.name), "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, "A set down at the seat by hand")
		landed := placementsOf(t, db, a.ID)[0].Seq
		order := createTestOrder(t, db, sd.StorageNode.ID)
		claimBinForTest(t, db, a.ID, order.ID)
		epoch, announced := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))
		fence := &ReleaseFence{Station: station, Log: &LogAnchor{Station: station, Era: 1, ID: 3}}
		release := func() int {
			t.Helper()
			n := c.count
			if c.fallback {
				testutil.MustNoErr(t, manifest.SyncOrClearForReleasedNoOwnerFenced(a.ID, order.ID, &n, "operator", fence),
					c.name+": the release")
			} else {
				testutil.MustNoErr(t, manifest.SyncOrClearForReleasedFenced(a.ID, order.ID, &n,
					protocol.DispositionReleasePartial, "operator", fence), c.name+": the release")
			}
			return binRemaining(t, db, a.ID)
		}
		var written int
		if c.behind {
			written = release()
			logAt(t, db, station, seat, a.ID, landed, 1, "draw", "draw", "release", "draw", "draw")
		} else {
			logAt(t, db, station, seat, a.ID, landed, 1, "draw", "draw", "release", "draw", "draw")
			written = release()
		}
		if got, adj := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID)); got != epoch || adj != announced {
			t.Errorf("%s: the release left A at epoch %d with %d announcement(s), want epoch %d and %d: "+
				"a release at its log row ends no generation", c.name, got, adj, epoch, announced)
		}
		if written != c.written {
			t.Errorf("%s: the release wrote A at %d, want %d", c.name, written, c.written)
		}
		f, err := stationlog.Fold(db.DB, a.ID)
		testutil.MustNoErr(t, err, c.name+": fold A")
		if f.Count != c.count-2 || f.Rows != 2 || f.From.Count != c.count || f.From.Station != station ||
			f.From.Era != 1 || f.From.Anchor != 3 || !f.From.Edge {
			t.Errorf("%s: A folds to %+v, want %d from the count at %s's row 3 and the two strokes after it",
				c.name, f, c.count-2, station)
		}
		if stored := binRemaining(t, db, a.ID); stored != f.Count {
			t.Errorf("%s: A is stored at %d and folds to %d: one bin, two counts", c.name, stored, f.Count)
		}
	}
}

// TestRelease_AClearBehindALaterCountStaysAtZeroAndIsNamed: the station
// released cart A empty at row 1 of its log and a person counted 30 on it at
// row 2; Core applied the page before the release. A's latest count is the
// person's, so it folds to 30, and the release has just emptied it: a cleared
// bin is not written back to 30. It stays at 0, and the doubt list names it
// with both numbers until its next clear.
func TestRelease_AClearBehindALaterCountStaysAtZeroAndIsNamed(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	const station = "edge-clearlate.line"
	seat := ownedSeat(t, db, "CLEARLATE-SEAT", station)
	setApplied(t, db, station, 1, 0)
	a := createTestBin(t, db, sd.StorageNode.ID, "BIN-CLEARLATE", "PART-A", 20)
	_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
	testutil.MustNoErr(t, err, "A set down at the seat by hand")
	landed := placementsOf(t, db, a.ID)[0].Seq
	order := createTestOrder(t, db, sd.StorageNode.ID)
	claimBinForTest(t, db, a.ID, order.ID)
	zero, thirty := 0, 30
	if out := countedAt(t, db, station, seat, a.ID, landed, 1, stationRow{kind: stationlog.KindRelease},
		stationRow{kind: stationlog.KindCount, count: &thirty, by: "counter"}); out != stationlog.Stored {
		t.Fatalf("the page: %v, want stored", out)
	}
	if got := binRemaining(t, db, a.ID); got != 30 {
		t.Fatalf("the person's count left A at %d, want 30", got)
	}
	testutil.MustNoErr(t, manifest.SyncOrClearForReleasedNoOwnerFenced(a.ID, order.ID, &zero, "operator",
		&ReleaseFence{Station: station, Log: &LogAnchor{Station: station, Era: 1, ID: 1}}), "the release")
	if got := binRemaining(t, db, a.ID); got != 0 {
		t.Errorf("the release left the emptied A at %d, want 0", got)
	}
	named := func() string {
		v, err := NewInventoryService(db).Loop(context.Background(), time.Now(), 30*time.Minute, testMarks)
		testutil.MustNoErr(t, err, "loop")
		out := ""
		for _, d := range v.Doubt {
			if d.BinID == a.ID && d.Count != nil {
				out += fmt.Sprintf("%s %d against %d;", d.Reason, d.UOP, *d.Count)
			}
		}
		return out
	}
	if got := named(); got != "counts_apart 0 against 30;" {
		t.Errorf("the doubt list says %q of A, want its two counts, 0 against 30", got)
	}
	_, err = manifest.ClearForReuse(a.ID, nil, protocol.DeclaredByPerson)
	testutil.MustNoErr(t, err, "a person clears A")
	if got := named(); got != "" {
		t.Errorf("after A's next clear the doubt list still says %q of it", got)
	}
}

// TestRecordProducedBin_AtItsLogRowStrokesAfterTheRowCountOnce: a station's
// full cart A, released at row 1 of its log with 97 made, reaches Core after
// the page that charged A one part at row 2 (a cart being filled is charged
// nothing past its RELEASE, so this is the rule, not an ordinary swap). The
// three counts the record declares stand at row 1, and A is written folded
// from the last of them: 99 of the declared 100.
func TestRecordProducedBin_AtItsLogRowStrokesAfterTheRowCountOnce(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	const station = "edge-madeatrow.line"
	seat := ownedSeat(t, db, "MADEATROW-SEAT", station)
	setApplied(t, db, station, 1, 0)
	a := createTestBin(t, db, sd.StorageNode.ID, "BIN-MADEATROW", "PART-A", 20)
	_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
	testutil.MustNoErr(t, err, "A set down at the seat by hand")
	logAt(t, db, station, seat, a.ID, placementsOf(t, db, a.ID)[0].Seq, 1, "release", "draw")
	testutil.MustNoErr(t, manifest.RecordProducedBin(a.ID, `{"items":[]}`, sd.Payload.Code, 97, "",
		&DeclaredFull{Pack: 100, DeclaredQty: 100, CalledBy: "operator-7"},
		&LogAnchor{Station: station, Era: 1, ID: 1}), "the record")
	f, err := stationlog.Fold(db.DB, a.ID)
	testutil.MustNoErr(t, err, "fold A")
	if stored := binRemaining(t, db, a.ID); stored != 99 || f.Count != 99 || f.From.Count != 100 || f.From.Anchor != 1 {
		t.Errorf("A is stored at %d and folds to %+v, want both 99: 100 at row 1, less the stroke after it", stored, f)
	}
}

// TestRecordCount_AtItsLogRowStrokesAfterTheRowCountOnce: a person's count of
// 30 at a station on the log names a row of its log; the strokes charging
// cart A (set down at the seat by hand at 20, one part each) are rows 1-6 of
// era 1. Ahead, Core applied rows 1-4 before the count at row 2 reached it: A
// is written at 28, the two strokes after the row kept once. Behind, Core
// applied rows 1-2 before the count at row 4: A is written at 30, and rows
// 3-4 arriving later are inside the count. Either way A's generation is kept,
// the asking station's reply carries no stream fence, A folds to 30 less the
// strokes of rows 1-6 after the count's row, and row 7 takes one more.
func TestRecordCount_AtItsLogRowStrokesAfterTheRowCountOnce(t *testing.T) {
	t.Parallel()
	deref := func(p *int64) string {
		if p == nil {
			return "none"
		}
		return strconv.FormatInt(*p, 10)
	}
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	for _, c := range []struct {
		name            string
		applied, row    int64
		written, folded int
	}{
		{name: "ahead", applied: 4, row: 2, written: 28, folded: 26},
		{name: "behind", applied: 2, row: 4, written: 30, folded: 28},
	} {
		station := "edge-countrow-" + c.name + ".line"
		seat := ownedSeat(t, db, "COUNTROW-"+strings.ToUpper(c.name), station)
		setApplied(t, db, station, 1, 0)
		a := createTestBin(t, db, sd.StorageNode.ID, "BIN-COUNTROW-"+strings.ToUpper(c.name), "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, "A set down at the seat by hand")
		landed := placementsOf(t, db, a.ID)[0].Seq
		draws := func(first, last int64) {
			t.Helper()
			kinds := make([]string, last-first+1)
			for i := range kinds {
				kinds[i] = stationlog.KindDraw
			}
			logAt(t, db, station, seat, a.ID, landed, first, kinds...)
		}
		draws(1, c.applied)
		epoch := binEpoch(t, db, a.ID)
		res, err := binSvc.RecordCountAtLogRow(placedBinAt(t, db, a.ID), 30, "edge-operator",
			&LogAnchor{Station: station, Era: 1, ID: c.row}, nil)
		testutil.MustNoErr(t, err, c.name+": the count")
		if got := binRemaining(t, db, a.ID); got != c.written {
			t.Errorf("%s: the count at row %d with rows 1-%d applied wrote A at %d, want %d",
				c.name, c.row, c.applied, got, c.written)
		}
		if net, seq, st := res.FenceFor(station); net != nil || seq != nil || st != "" {
			t.Errorf("%s: the reply to %s carries a stream fence (net %s, seq %s, %q), want none: "+
				"its count stands at its row", c.name, station, deref(net), deref(seq), st)
		}
		if got := binEpoch(t, db, a.ID); got != epoch {
			t.Errorf("%s: the count left A at epoch %d, want %d", c.name, got, epoch)
		}
		draws(c.applied+1, 6)
		f, err := stationlog.Fold(db.DB, a.ID)
		testutil.MustNoErr(t, err, c.name+": fold A")
		if f.Count != c.folded || f.Rows != 30-c.folded || f.From.Count != 30 || f.From.Anchor != c.row || !f.From.Edge {
			t.Errorf("%s: A folds to %+v, want %d from the count at row %d and the strokes of rows %d-6",
				c.name, f, c.folded, c.row, c.row+1)
		}
		draws(7, 7)
		if f, err = stationlog.Fold(db.DB, a.ID); err != nil || f.Count != c.folded-1 {
			t.Errorf("%s: after row 7 A folds to %+v (%v), want %d", c.name, f, err, c.folded-1)
		}
	}
}

// TestRecordCount_BehindACorrectionItIsToldAsOfTheRowCoreHas: rows 1-6 of a
// station's log, a stroke each on cart A, reach Core before its count of 35 at
// row 2, and Core keeps the seat a correction of a cart's count. As of a row
// after the count's, the seat takes no count at row 2 any more, so Core tells it
// what it holds A at as of row 6, its last; the answer still says 35. As of any
// other row, or of another cart, seat or kind, the count is told at its row.
func TestRecordCount_BehindACorrectionItIsToldAsOfTheRowCoreHas(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	for _, c := range []struct {
		name       string
		era, asOf  int64  // the correction's row
		other      string // what it is not of the count's: its cart, node or kind
		told, asAt int64  // what the station is told, and the row of era 1 it is as of
	}{
		{name: "the row after", era: 1, asOf: 3, told: 31, asAt: 6},
		{name: "the last row", era: 1, asOf: 6, told: 31, asAt: 6},
		{name: "the count's row", era: 1, asOf: 2, told: 35, asAt: 2},
		{name: "an earlier era", era: 0, asOf: 9, told: 35, asAt: 2},
		{name: "a row Core has not", era: 1, asOf: 7, told: 35, asAt: 2},
		{name: "another cart", era: 1, asOf: 6, other: "cart", told: 35, asAt: 2},
		{name: "another node", era: 1, asOf: 6, other: "node", told: 35, asAt: 2},
		{name: "the seat", era: 1, asOf: 6, other: "kind", told: 35, asAt: 2},
	} {
		label := strings.ToUpper(strings.NewReplacer(" ", "-", "'", "").Replace(c.name))
		station := "edge-behind-" + strings.ToLower(label) + ".line"
		seat := ownedSeat(t, db, "BEHIND-"+label, station)
		setApplied(t, db, station, 1, 0)
		a := createTestBin(t, db, sd.StorageNode.ID, "BIN-BEHIND-"+label, "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, "A set down at the seat by hand")
		logAt(t, db, station, seat, a.ID, placementsOf(t, db, a.ID)[0].Seq, 1, slices.Repeat([]string{stationlog.KindDraw}, 6)...)
		cart, node, kind := a.ID, seat.Name, "count"
		switch c.other {
		case "cart":
			cart++
		case "node":
			node += "-2"
		case "kind":
			kind = "seat"
		}
		_, err = db.Exec(`INSERT INTO station_log_corrections (station_uid, node, kind, cart, count, as_of_era, as_of, cause, state, sent_at)
			VALUES ($1, $2, $3, $4, 14, $5, $6, 'a test', 'held', now())`, station, node, kind, cart, c.era, c.asOf)
		testutil.MustNoErr(t, err, c.name+": the correction")
		res, err := binSvc.RecordCountAtLogRow(placedBinAt(t, db, a.ID), 35, "edge-operator", &LogAnchor{Station: station, Era: 1, ID: 2}, nil)
		testutil.MustNoErr(t, err, c.name+": the count")
		if held := binRemaining(t, db, a.ID); held != 31 || res.Actual != 35 {
			t.Errorf("%s: Core holds A at %d and answers %d, want 31, the count less rows 3-6, and 35 as counted", c.name, held, res.Actual)
		}
		adj := fencedTo(t, db, a.ID)[station]
		if int64(adj.NewRemaining) != c.told || adj.LogEra != 1 || adj.LogID != c.asAt || adj.AsOfNet != nil {
			t.Errorf("%s: the station is told %d as of row %d/%d (fence %v), want %d as of 1/%d with none", c.name, adj.NewRemaining,
				adj.LogEra, adj.LogID, adj.AsOfNet, c.told, c.asAt)
		}
	}
}

// TestDeclaration_AnActsCountStandsAtItsRow: a person's LOAD of 20, the LOAD of
// 20 that replaces a tote of 30, or that tote's CLEAR is row 4 of a station's log
// and runs as an act, when Core has the station's rows through 2, 4 or 6, a
// stroke on the bin each. Whichever, it is declared at row 4 by the station, the
// strokes after it come off it once, those before it are on the load before, and
// the station is told its count as of row 4. What a CLEAR or a REPLACE took is
// the tote as of row 4, in its ledger row and to its caller. Where Core keeps the
// seat a correction as of row 6 the station is told what the bin holds as of that
// row. A count of 40 a person made at Core after the press refuses a LOAD, and
// nothing is written; a CLEAR takes the 40 and stays at 0.
func TestDeclaration_AnActsCountStandsAtItsRow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	announcer := announcingService(db)
	binSvc := NewBinService(db, announcer)
	n := int64(20)
	for _, press := range []struct {
		name    string
		n       int // the count it declares
		empties bool
		do      func(id int64, beside Beside) error
	}{
		{"LOAD", 20, false, func(id int64, beside Beside) error {
			_, _, err := announcer.LoadAtLine(id, `{"items":[{"part_number":"P1"}]}`, sd.Payload.Code, &n, beside)
			return err
		}},
		{"REPLACE", 20, true, func(id int64, beside Beside) error {
			_, _, err := announcer.ReplaceAtLine(id, `{"items":[{"part_number":"P1"}]}`, sd.Payload.Code, &n, beside)
			return err
		}},
		{"CLEAR", 0, true, func(id int64, beside Beside) error {
			_, err := announcer.ClearForReuseResolved(id, func(*sql.Tx) (*int64, error) { return nil, nil }, protocol.DeclaredByLifecycle, nil, beside)
			return err
		}},
	} {
		for _, c := range []struct {
			applied   int64
			corrected bool
			counted   bool
			since     int // the strokes after row 4 in the number the station is told
			asOf      int64
		}{
			{applied: 2, asOf: 4},
			{applied: 4, asOf: 4},
			{applied: 6, asOf: 4},
			{applied: 6, corrected: true, since: 2, asOf: 6},
			{applied: 4, counted: true, asOf: 4},
			{applied: 6, counted: true, asOf: 6},
		} {
			name := fmt.Sprintf("%s, Core has rows 1-%d, corrected %t, counted %t", press.name, c.applied, c.corrected, c.counted)
			station := fmt.Sprintf("edge-actrow-%s-%d-%t-%t.line", press.name, c.applied, c.corrected, c.counted)
			seat := ownedSeat(t, db, "SEAT-"+station, station)
			_, err := db.Exec(`INSERT INTO edge_registry (station_uid, clock_offset_ms) VALUES ($1, 0)`, station)
			testutil.MustNoErr(t, err, "the station and its clock")
			setApplied(t, db, station, 1, 0)
			a := createTestBin(t, db, sd.StorageNode.ID, "BIN-"+station, sd.Payload.Code, 30)
			_, err = binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
			testutil.MustNoErr(t, err, "the bin set down at the seat by hand")
			landed := placementsOf(t, db, a.ID)[0].Seq
			draws := func(first, last int64) {
				t.Helper()
				for id := first; id <= last; id++ {
					logAt(t, db, station, seat, a.ID, landed, id, stationlog.KindDraw)
				}
			}
			draws(1, c.applied)
			if c.corrected {
				_, err = db.Exec(`INSERT INTO station_log_corrections (station_uid, node, kind, cart, count, as_of_era, as_of, cause, state, sent_at)
					VALUES ($1, $2, 'count', $3, 14, 1, 6, 'a test', 'held', now())`, station, seat.Name, a.ID)
				testutil.MustNoErr(t, err, name+": the correction")
			}
			pressed := time.Now().Add(-time.Minute)
			if c.counted {
				_, err = binSvc.RecordCount(placedBinAt(t, db, a.ID), 40, "core-counter")
				testutil.MustNoErr(t, err, name+": the count at Core")
			}
			epoch, before := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))

			var wrote Written
			err = press.do(a.ID, Beside{Pressed: &LogAnchor{Station: station, Era: 1, ID: 4, Pressed: pressed},
				Then: func(_ *sql.Tx, w Written) error { wrote = w; return nil }})
			if c.counted && press.n != 0 {
				var since *CountedSinceError
				if !errors.As(err, &since) || since.Count != 40 || binEpoch(t, db, a.ID) != epoch || binRemaining(t, db, a.ID) != 40 {
					t.Errorf("%s: the press answered %v and left the bin at %d, want it refused with the 40 and nothing written", name,
						err, binRemaining(t, db, a.ID))
				}
				continue
			}
			testutil.MustNoErr(t, err, name)
			after, gone, told := int(max(c.applied, 4)-4), 30-int(min(c.applied, 4)), press.n-c.since
			if c.counted {
				after, gone = 0, 40
			}
			if got, want := binRemaining(t, db, a.ID), press.n-after; got != want {
				t.Errorf("%s: the bin is written at %d, want %d", name, got, want)
			}
			if press.empties {
				var before int
				testutil.MustNoErr(t, db.QueryRow(`SELECT before_uop FROM bin_uop_ledger WHERE bin_id = $1 AND op = 'clear_for_reuse'`, a.ID).Scan(&before), name)
				if wrote.Gone != gone || before != gone {
					t.Errorf("%s: it took %d from the bin and its ledger row says %d, want %d", name, wrote.Gone, before, gone)
				}
			}
			adjs := outboxAdjustments(t, db, a.ID)[before:]
			last := adjs[len(adjs)-1]
			if last.NewRemaining != told || last.LogEra != 1 || last.LogID != c.asOf || last.Epoch != binEpoch(t, db, a.ID) {
				t.Errorf("%s: the station is told %d as of row %d/%d under epoch %d, want %d as of 1/%d under the bin's", name,
					last.NewRemaining, last.LogEra, last.LogID, last.Epoch, told, c.asOf)
			}
			if wrote.Epoch != last.Epoch || wrote.Told != told || wrote.AsOf == nil || wrote.AsOf.ID != c.asOf {
				t.Errorf("%s: the press's own transaction is given %+v (as of %+v), want what the station is told", name, wrote, wrote.AsOf)
			}
			if c.counted {
				continue
			}
			draws(c.applied+1, 7)
			f, err := stationlog.Fold(db.DB, a.ID)
			testutil.MustNoErr(t, err, name+": fold the bin")
			if got, want := binRemaining(t, db, a.ID), press.n-3; got != want || f.Count != want || !f.From.Edge || f.From.Anchor != 4 {
				t.Errorf("%s: with rows 1-7 here the bin holds %d and folds to %+v, want %d from the station's own row 4", name, got, f, want)
			}
		}
	}
}

// TestRecordCount_OnePressedBeforeACountAtCoreIsRefused: a person counts the
// bin 30 at Core; a station's count of 35 is refused with that count, and
// writes nothing, where it was pressed before it, read on the station's clock,
// and stands where it was pressed after it. It stands too where it does not say
// when it was pressed, where Core has no clock for the station, and where the
// bin has been moved since the count at Core. Banded either side of the moment,
// each with the station's clock right, an hour slow and a minute fast.
func TestRecordCount_OnePressedBeforeACountAtCoreIsRefused(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-pressed.line"
	seat := ownedSeat(t, db, "PRESSED-SEAT", station)
	registerEdgeSchema(t, db, station, edgeSchema)
	setApplied(t, db, station, 1, 0)
	a := createTestBin(t, db, sd.StorageNode.ID, "BIN-PRESSED", "PART-A", 60)
	move := func(to int64) {
		t.Helper()
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), to)
		testutil.MustNoErr(t, err, "move the bin by hand")
	}
	move(seat.ID)
	clock := func(offset *int64) {
		t.Helper()
		_, err := db.Exec(`UPDATE edge_registry SET clock_offset_ms = $2 WHERE station_uid = $1`, station, offset)
		testutil.MustNoErr(t, err, "the station's clock")
	}
	// line counts 35 at the station and says whether it stood.
	line := func(pressed time.Time) (bool, *CountedSinceError) {
		t.Helper()
		_, err := binSvc.RecordCountAtLogRow(placedBinAt(t, db, a.ID), 35, "edge-operator",
			&LogAnchor{Station: station, Era: 1, ID: 1, Pressed: pressed}, nil)
		var since *CountedSinceError
		if err != nil && !errors.As(err, &since) {
			t.Fatalf("the line's count: %v", err)
		}
		return binRemaining(t, db, a.ID) == 35, since
	}
	// core counts 30 at Core and answers when, on Core's clock.
	core := func() (at time.Time) {
		t.Helper()
		_, err := binSvc.RecordCount(placedBinAt(t, db, a.ID), 30, "core-counter")
		testutil.MustNoErr(t, err, "the count at Core")
		testutil.MustNoErr(t, db.QueryRow(`SELECT declared_at FROM bin_declarations WHERE bin_id = $1
			ORDER BY id DESC LIMIT 1`, a.ID).Scan(&at), "when it was made")
		return at
	}
	for _, off := range []time.Duration{0, -time.Hour, time.Minute} {
		ms := off.Milliseconds()
		clock(&ms)
		for _, pressed := range []time.Duration{-10 * time.Minute, -time.Second, time.Second, 10 * time.Minute} {
			at := core()
			stood, since := line(at.Add(off + pressed))
			if stood != (pressed > 0) || (since == nil) != stood || (since != nil && (since.Count != 30 || !since.At.Equal(at))) {
				t.Errorf("the station's clock %v off, the line's 35 pressed %v from Core's 30: stood %t, refused with %+v, "+
					"want it to stand only where it was pressed after", off, pressed, stood, since)
			}
		}
	}
	if stood, since := line(time.Time{}); !stood {
		t.Errorf("a count that does not say when it was pressed is refused with %+v, want it to stand", since)
	}
	at := core()
	clock(nil)
	if stood, since := line(at.Add(-time.Minute)); !stood {
		t.Errorf("a count from a station with no clock at Core is refused with %+v, want it to stand", since)
	}
	var right int64
	clock(&right)
	at = core()
	move(sd.StorageNode.ID)
	move(seat.ID)
	if stood, since := line(at.Add(-time.Minute)); !stood {
		t.Errorf("a count of a bin moved since Core's is refused with %+v, want it to stand", since)
	}
}

// TestConfirmClaim_AtItsLogRowTheCountStandsThereAndNothingBumps: the
// Material page's count of cart A (set down at a seat of a station on the log
// by hand at 20) is row 3 of era 1 of the station's log; rows 1-2 and 4-5 are
// strokes charging A, one part each. The claim lifting A applies the count at
// row 3 (ConfirmClaimAtLogRowTx) whether Core applied the rows before it
// (ahead) or after it (behind): declared there, A's generation kept, nothing
// announced. Ahead, a partial of 10 is written at 8; behind, at 10; an emptied
// A at -2 and at 0. Each folds to its count less the two strokes after the
// row, once, row 6 takes one more, and its stored count is that fold. With no row the claim declares at Core, bumps and
// announces, as ConfirmClaimTx does.
func TestConfirmClaim_AtItsLogRowTheCountStandsThereAndNothingBumps(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	for _, c := range []struct {
		name           string
		behind, noRow  bool
		count, written int
	}{
		{name: "ahead", count: 10, written: 8},
		{name: "behind", behind: true, count: 10, written: 10},
		{name: "empty", count: 0, written: -2},
		{name: "emptybehind", behind: true, count: 0, written: 0},
		{name: "norow", noRow: true, count: 10, written: 10},
	} {
		station := "edge-claimrow-" + c.name + ".line"
		seat := ownedSeat(t, db, "CLAIMROW-"+strings.ToUpper(c.name), station)
		setApplied(t, db, station, 1, 0)
		a := createTestBin(t, db, sd.StorageNode.ID, "BIN-CLAIMROW-"+strings.ToUpper(c.name), "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, "A set down at the seat by hand")
		landed := placementsOf(t, db, a.ID)[0].Seq
		order := createAskingTestOrder(t, db, sd.LineNode.ID)
		testdb.ReserveBin(t, db, order.ID, a.ID)
		var at *LogAnchor
		if !c.noRow {
			at = &LogAnchor{Station: station, Era: 1, ID: 3}
		}
		claim := func() int {
			t.Helper()
			n := c.count
			tx, err := db.Begin()
			testutil.MustNoErr(t, err, c.name+": begin the claim")
			defer tx.Rollback()
			testutil.MustNoErr(t, audit.LockAnchorsTx(tx, a.ID), c.name+": lock A's station")
			testutil.MustNoErr(t, manifest.ConfirmClaimAtLogRowTx(tx, a.ID, order.ID, &n, at), c.name+": the claim")
			testutil.MustNoErr(t, tx.Commit(), c.name+": commit the claim")
			return binRemaining(t, db, a.ID)
		}
		rows := func() { logAt(t, db, station, seat, a.ID, landed, 1, "draw", "draw", "count", "draw", "draw") }
		epoch, announced := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))
		if c.noRow {
			written := claim()
			f, err := stationlog.Fold(db.DB, a.ID)
			testutil.MustNoErr(t, err, c.name+": fold A")
			if got, adj := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID)); written != c.written ||
				got == epoch || adj != announced+1 || f.From.Edge || f.From.Count != c.count {
				t.Errorf("%s: A at %d, epoch %d (was %d), %d announcement(s) (was %d), declared %+v; want %d, "+
					"a new generation announced once, declared at Core", c.name, written, got, epoch, adj, announced,
					f.From, c.written)
			}
			continue
		}
		if !c.behind {
			rows()
		}
		written := claim()
		if c.behind {
			rows()
		}
		if got, adj := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID)); got != epoch || adj != announced {
			t.Errorf("%s: the claim left A at epoch %d with %d announcement(s), want epoch %d and %d: "+
				"a count at its log row ends no generation", c.name, got, adj, epoch, announced)
		}
		if written != c.written {
			t.Errorf("%s: the claim wrote A at %d, want %d", c.name, written, c.written)
		}
		op := audit.OpSyncUOPAndClaim
		if c.count <= 0 {
			op = audit.OpClearAndClaim
		}
		f, err := stationlog.Fold(db.DB, a.ID)
		testutil.MustNoErr(t, err, c.name+": fold A")
		if f.Count != c.count-2 || f.Rows != 2 || f.From.Count != c.count || f.From.Station != station ||
			f.From.Era != 1 || f.From.Anchor != 3 || !f.From.Edge || f.From.Op != op {
			t.Errorf("%s: A folds to %+v, want %d from the count at %s's row 3 and the two strokes after it",
				c.name, f, c.count-2, station)
		}
		logAt(t, db, station, seat, a.ID, landed, 6, "draw")
		if f, err := stationlog.Fold(db.DB, a.ID); err != nil || f.Count != c.count-3 || binRemaining(t, db, a.ID) != f.Count {
			t.Errorf("%s: after row 6 A is stored at %d and folds to %+v (%v), want both %d", c.name,
				binRemaining(t, db, a.ID), f, err, c.count-3)
		}
	}
}

// TestConfirmClaim_ARowCountsWhereItsStationCountsFromItsLogForItsCart: the
// claim lifting cart A applies the Material page's count of 10 at its row,
// row 3 of era 1 (declared there, A's generation kept, nothing announced),
// only where Core counts the station from its log at that row and the row,
// when Core holds it, is a count of A: no cutover row (born on the log, or a
// box started fresh under a uid that sent bin deltas) or a row above the
// cutover row; a row Core does not hold yet is taken on the order's word. Else
// it claims as ConfirmClaimTx does, at Core with a new generation announced: a
// row Core does not hold of a station that sent bin deltas with no cutover row
// held, a row below the cutover row, a held row naming another cart or none.
func TestConfirmClaim_ARowCountsWhereItsStationCountsFromItsLogForItsCart(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	const (
		ofA     = int64(0)  // the held count row names A
		ofNone  = int64(-1) // it names no cart
		ofOther = int64(-2) // it names another cart
	)
	for i, c := range []struct {
		name  string
		rows  []string // the rows Core holds from row 1 (row 3 is the count's when held)
		of    int64    // the cart the held count row names
		old   bool     // Core applied a bin delta of the station's before
		atRow bool
	}{
		{"born on the log", []string{"draw", "draw", "count"}, ofA, false, true},
		{"born on the log, the row not held yet", []string{"draw", "draw"}, ofA, false, true},
		{"above the cutover", []string{"cutover", "draw", "count"}, ofA, true, true},
		{"above the cutover, the row not held yet", []string{"cutover"}, ofA, true, true},
		{"bin deltas and no cutover", []string{"draw", "draw", "count"}, ofA, true, true},
		{"bin deltas and no cutover, the row not held yet", []string{"draw", "draw"}, ofA, true, false},
		{"below the cutover", []string{"draw", "draw", "count", "draw", "cutover"}, ofA, true, false},
		{"the row names another cart", []string{"draw", "draw", "count"}, ofOther, false, false},
		{"the row names no cart", []string{"draw", "draw", "count"}, ofNone, false, false},
	} {
		station := fmt.Sprintf("edge-claimcounts-%d.line", i)
		seat := ownedSeat(t, db, fmt.Sprintf("CLAIMCOUNTS-%d", i), station)
		setApplied(t, db, station, 1, 0)
		a := createTestBin(t, db, sd.StorageNode.ID, fmt.Sprintf("BIN-CLAIMCOUNTS-%d", i), "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, c.name+": A set down at the seat by hand")
		landed := placementsOf(t, db, a.ID)[0].Seq
		if c.old {
			_, err := db.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq)
				VALUES ($1, $2, $3, 1, 1)`, station, protocol.InvDeltaScopeBin, fmt.Sprint(a.ID))
			testutil.MustNoErr(t, err, c.name+": a bin delta Core applied")
		}
		for j, kind := range c.rows {
			cart := a.ID
			switch {
			case kind != "count":
			case c.of == ofNone:
				cart = 0
			case c.of == ofOther:
				cart = a.ID + 1000
			}
			logAt(t, db, station, seat, cart, landed, int64(j+1), kind)
		}
		order := createAskingTestOrder(t, db, sd.LineNode.ID)
		testdb.ReserveBin(t, db, order.ID, a.ID)
		epoch, announced := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))
		n := 10
		tx, err := db.Begin()
		testutil.MustNoErr(t, err, c.name+": begin the claim")
		testutil.MustNoErr(t, audit.LockAnchorsTx(tx, a.ID), c.name+": lock A's station")
		testutil.MustNoErr(t, manifest.ConfirmClaimAtLogRowTx(tx, a.ID, order.ID, &n, &LogAnchor{Station: station, Era: 1, ID: 3}),
			c.name+": the claim")
		testutil.MustNoErr(t, tx.Commit(), c.name+": commit the claim")
		f, err := stationlog.Fold(db.DB, a.ID)
		testutil.MustNoErr(t, err, c.name+": fold A")
		got, adj := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))
		atRow := got == epoch && adj == announced && f.From.Edge && f.From.Station == station && f.From.Era == 1 &&
			f.From.Anchor == 3 && f.From.Count == 10
		atCore := got != epoch && adj == announced+1 && !f.From.Edge && f.From.Count == 10
		if (c.atRow && !atRow) || (!c.atRow && !atCore) {
			t.Errorf("%s: A at epoch %d (was %d), %d announcement(s) (was %d), declared %+v; want the count at "+
				"its row %t (else at Core, a new generation announced once)", c.name, got, epoch, adj, announced, f.From, c.atRow)
		}
	}
}

// declaredAt is binID's declarations, "op count", in write order: at row id
// of era 1 of station's log, or every one for id 0.
func declaredAt(t *testing.T, db *store.DB, binID int64, station string, id int64) []string {
	t.Helper()
	rows, err := db.Query(`SELECT op || ' ' || count FROM bin_declarations
		WHERE bin_id = $1 AND ($3 = 0 OR (station_uid = $2 AND era = 1 AND anchor = $3)) ORDER BY id`, binID, station, id)
	testutil.MustNoErr(t, err, "read the declarations")
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var d string
		testutil.MustNoErr(t, rows.Scan(&d), "a declaration")
		out = append(out, d)
	}
	testutil.MustNoErr(t, rows.Err(), "the declarations")
	return out
}

// TestPersonsCount_ARowOfTheLogIsDeclaredAtItsRowOnce: cart A (set down at a
// seat by hand at 20) is counted from its station's log; a page of the log
// carries a stroke on A, the Edge's count row of A at 10, and a stroke. A
// person's count (the Material page's, by the operator) is declared at its
// row as cycle_count, A's generation kept and nothing announced, A at 9 (the
// stroke after the row kept once), with no cutover row (born on the log, or a
// box started fresh under a uid that sent bin deltas) or above it; the page
// again declares nothing. Not declared, A counted as its strokes leave it: a
// count by no one, the three numbers the Edge took from Core, and a count
// below the cutover row, where the station does not count from its log.
func TestPersonsCount_ARowOfTheLogIsDeclaredAtItsRowOnce(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	ten := 10
	person := func(reason, by string) stationRow {
		return stationRow{kind: stationlog.KindCount, reason: reason, by: by, count: &ten}
	}
	typed := person("material_page", "operator")
	for i, c := range []struct {
		name     string
		old      bool     // Core applied a bin delta of the station's
		held     []string // rows Core holds from row 1, from an earlier page
		row      stationRow
		after    string // a row after the page's second stroke
		declared bool
		count    int // A after the page
	}{
		{name: "born on the log", row: typed, declared: true, count: 9},
		{name: "above the cutover", old: true, held: []string{"cutover"}, row: typed, declared: true, count: 9},
		{name: "by no one", row: person("material_page", ""), count: 18},
		{name: "the count door's reply", row: person("core_count", "operator"), count: 18},
		{name: "a fenced count", row: person("fenced", "operator"), count: 18},
		{name: "Core's adjustment, by a person", row: person("core", "operator"), count: 18},
		{name: "bin deltas, no cutover", old: true, row: typed, declared: true, count: 9},
		{name: "below the cutover", old: true, row: typed, after: "cutover", count: 20},
	} {
		station := fmt.Sprintf("edge-persons-%d.line", i)
		seat := ownedSeat(t, db, fmt.Sprintf("PERSONS-%d", i), station)
		setApplied(t, db, station, 1, 0)
		a := createTestBin(t, db, sd.StorageNode.ID, fmt.Sprintf("BIN-PERSONS-%d", i), "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, c.name+": A set down at the seat by hand")
		landed := placementsOf(t, db, a.ID)[0].Seq
		if c.old {
			_, err := db.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq)
				VALUES ($1, $2, $3, 1, 1)`, station, protocol.InvDeltaScopeBin, fmt.Sprint(a.ID))
			testutil.MustNoErr(t, err, c.name+": a bin delta Core applied")
		}
		if len(c.held) > 0 {
			logAt(t, db, station, seat, a.ID, landed, 1, c.held...)
		}
		first := int64(len(c.held)) + 1
		row := first + 1
		rows := []stationRow{{kind: stationlog.KindDraw}, c.row, {kind: stationlog.KindDraw}}
		if c.after != "" {
			rows = append(rows, stationRow{kind: c.after})
		}
		epoch, announced := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))
		if out := countedAt(t, db, station, seat, a.ID, landed, first, rows...); out != stationlog.Stored {
			t.Fatalf("%s: the page was %s, want stored", c.name, out)
		}
		want := []string{}
		if c.declared {
			want = []string{audit.OpCycleCount + " 10"}
		}
		got, written := declaredAt(t, db, a.ID, station, row), binRemaining(t, db, a.ID)
		if !reflect.DeepEqual(got, want) || written != c.count {
			t.Errorf("%s: A is declared %q at the count's row %d and counts %d; want %q and %d",
				c.name, got, row, written, want, c.count)
		}
		if adj := len(outboxAdjustments(t, db, a.ID)); binEpoch(t, db, a.ID) != epoch || adj != announced {
			t.Errorf("%s: A at epoch %d with %d announcement(s), want epoch %d and %d: a count at its row ends "+
				"no generation and is announced to no one", c.name, binEpoch(t, db, a.ID), adj, epoch, announced)
		}
		if c.declared {
			var counts string
			testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(string_agg(actor || ' ' || after_uop, ', ' ORDER BY id), '')
				FROM bin_uop_ledger WHERE bin_id = $1 AND op = $2`, a.ID, audit.OpCycleCount).Scan(&counts),
				c.name+": A's ledger")
			if counts != "operator 10" {
				t.Errorf("%s: A's cycle_count ledger rows are %q, want the operator's 10", c.name, counts)
			}
			before := declaredAt(t, db, a.ID, station, 0)
			if out := countedAt(t, db, station, seat, a.ID, landed, first, rows...); out != stationlog.Repeat {
				t.Fatalf("%s: the page again was %s, want a repeat", c.name, out)
			}
			if got := declaredAt(t, db, a.ID, station, 0); binRemaining(t, db, a.ID) != c.count ||
				!reflect.DeepEqual(got, before) {
				t.Errorf("%s: after the page again A counts %d, declared %q; want %d, declared %q as before",
					c.name, binRemaining(t, db, a.ID), got, c.count, before)
			}
		}
	}
}

// TestPersonsCount_AClaimAndThePageDeclareTheCountOnce: the Material page's
// count of cart A (set down at a seat by hand at 20), by the operator, is row
// 2 of its station's log between two strokes, and the claim lifting A names
// that row (ConfirmClaimAtLogRowTx). Whichever reaches Core first, the
// count is declared once, at row 2: the page's apply first, the claim
// declares nothing new and A's count stands; the claim first, on the order's
// word, the page's apply declares nothing new. A's generation is kept and
// nothing announced; the stroke after the row counts once. An emptied A
// (a count of 0, the page first) is cleared by the claim, folded at 0 from
// the row.
func TestPersonsCount_AClaimAndThePageDeclareTheCountOnce(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	for _, c := range []struct {
		name       string
		claimFirst bool
		count      int
		op         string // the declaration at row 2
	}{
		{name: "the page first", count: 10, op: audit.OpCycleCount},
		{name: "the claim first", claimFirst: true, count: 10, op: audit.OpSyncUOPAndClaim},
		{name: "the page first, emptied", count: 0, op: audit.OpClearAndClaim},
	} {
		station := "edge-personsclaim-" + strings.ReplaceAll(c.name, " ", "") + ".line"
		seat := ownedSeat(t, db, "PERSONSCLAIM-"+strings.ToUpper(strings.ReplaceAll(c.name, " ", "")), station)
		setApplied(t, db, station, 1, 0)
		a := createTestBin(t, db, sd.StorageNode.ID, "BIN-PERSONSCLAIM-"+strings.ReplaceAll(c.name, " ", ""), "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, c.name+": A set down at the seat by hand")
		landed := placementsOf(t, db, a.ID)[0].Seq
		order := createAskingTestOrder(t, db, sd.LineNode.ID)
		testdb.ReserveBin(t, db, order.ID, a.ID)
		n := c.count
		rows := []stationRow{{kind: stationlog.KindDraw}, {kind: stationlog.KindCount, by: "operator", count: &n}}
		if n > 0 {
			rows = append(rows, stationRow{kind: stationlog.KindDraw})
		}
		page := func() {
			t.Helper()
			if out := countedAt(t, db, station, seat, a.ID, landed, 1, rows...); out != stationlog.Stored {
				t.Fatalf("%s: the page was %s, want stored", c.name, out)
			}
		}
		claim := func() {
			t.Helper()
			n := c.count
			tx, err := db.Begin()
			testutil.MustNoErr(t, err, c.name+": begin the claim")
			defer tx.Rollback()
			testutil.MustNoErr(t, audit.LockAnchorsTx(tx, a.ID), c.name+": lock A's station")
			testutil.MustNoErr(t, manifest.ConfirmClaimAtLogRowTx(tx, a.ID, order.ID, &n, &LogAnchor{Station: station, Era: 1, ID: 2}),
				c.name+": the claim")
			testutil.MustNoErr(t, tx.Commit(), c.name+": commit the claim")
		}
		epoch, announced := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))
		after := max(c.count-1, 0)
		if c.claimFirst {
			claim()
			page()
		} else {
			page()
			if got, want := declaredAt(t, db, a.ID, station, 2), []string{fmt.Sprintf("%s %d", audit.OpCycleCount, c.count)}; !reflect.DeepEqual(got, want) || binRemaining(t, db, a.ID) != after {
				t.Fatalf("%s: before the claim A is declared %q at row 2 and counts %d; want %q and %d",
					c.name, got, binRemaining(t, db, a.ID), want, after)
			}
			claim()
		}
		got := declaredAt(t, db, a.ID, station, 0)
		f, err := stationlog.Fold(db.DB, a.ID)
		testutil.MustNoErr(t, err, c.name+": fold A")
		b, err := db.GetBin(a.ID)
		testutil.MustNoErr(t, err, c.name+": read A")
		switch {
		case c.count > 0 && !reflect.DeepEqual(got, []string{fmt.Sprintf("%s %d", c.op, c.count)}):
			t.Errorf("%s: A's declarations are %q, want one, %s %d at row 2", c.name, got, c.op, c.count)
		case f.Count != after || b.UOPRemaining != after || f.From.Anchor != 2 || f.From.Op != c.op:
			t.Errorf("%s: A counts %d and folds to %+v; want %d from the %s at row 2", c.name, b.UOPRemaining, f, after, c.op)
		case c.count == 0 && b.PayloadCode != "":
			t.Errorf("%s: the claim left A holding %q, want it emptied", c.name, b.PayloadCode)
		}
		if adj := len(outboxAdjustments(t, db, a.ID)); binEpoch(t, db, a.ID) != epoch || adj != announced {
			t.Errorf("%s: A at epoch %d with %d announcement(s), want epoch %d and %d", c.name, binEpoch(t, db, a.ID),
				adj, epoch, announced)
		}
		if c.count > 0 {
			logAt(t, db, station, seat, a.ID, landed, 4, stationlog.KindDraw)
			if f, err := stationlog.Fold(db.DB, a.ID); err != nil || f.Count != after-1 {
				t.Errorf("%s: after row 4 A folds to %+v (%v), want %d", c.name, f, err, after-1)
			}
		}
	}
}

// TestPersonsCount_TheCountDoorIsDeclaredOnceAtItsRow: the line's count door
// declares cart A (set down at a seat by hand at 20, two strokes counted from
// its station's log) at 30 at the row the Edge's head named, row 2
// (RecordCountAtLogRow). The Edge then writes Core's number as its count
// row, row 5, after two more strokes, and one stroke follows. Core declares
// A once, at row 2: the Edge's row is Core's number (core_count, or fenced),
// not a person's count, so the three strokes after row 2, the two between
// Core's answer and the Edge's row among them, count once: A is 27.
func TestPersonsCount_TheCountDoorIsDeclaredOnceAtItsRow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	for _, reason := range []string{"core_count", "fenced"} {
		station := "edge-persons-door-" + reason + ".line"
		seat := ownedSeat(t, db, "PERSONSDOOR-"+strings.ToUpper(reason), station)
		setApplied(t, db, station, 1, 0)
		a := createTestBin(t, db, sd.StorageNode.ID, "BIN-PERSONSDOOR-"+strings.ToUpper(reason), "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, reason+": A set down at the seat by hand")
		landed := placementsOf(t, db, a.ID)[0].Seq
		draw := stationRow{kind: stationlog.KindDraw}
		countedAt(t, db, station, seat, a.ID, landed, 1, draw, draw)
		_, err = binSvc.RecordCountAtLogRow(placedBinAt(t, db, a.ID), 30, "edge-operator",
			&LogAnchor{Station: station, Era: 1, ID: 2}, nil)
		testutil.MustNoErr(t, err, reason+": the count door")
		n := 30
		countedAt(t, db, station, seat, a.ID, landed, 3, draw, draw,
			stationRow{kind: stationlog.KindCount, reason: reason, by: "edge-operator", count: &n}, draw)
		got := declaredAt(t, db, a.ID, station, 0)
		f, err := stationlog.Fold(db.DB, a.ID)
		testutil.MustNoErr(t, err, reason+": fold A")
		if want := []string{audit.OpCycleCount + " 30"}; !reflect.DeepEqual(got, want) || f.From.Anchor != 2 ||
			binRemaining(t, db, a.ID) != 27 || f.Count != 27 {
			t.Errorf("%s: A is declared %q, counts %d and folds to %+v; want %q at row 2 and 27, each stroke after "+
				"the row once", reason, got, binRemaining(t, db, a.ID), f, want)
		}
	}
}

// waitWaiting waits until n backends of this test's database wait on a lock,
// and fails after five seconds.
func waitWaiting(t *testing.T, db *store.DB, n int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting), "who waits")
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never waited (%d of %d backends waiting)", what, waiting, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestDeclaration_EveryDoorAtCoreWaitsForTheStationBeforeItHoldsTheCart: each
// door that declares a cart's count at Core (audit.DeclarationOps, no Edge
// row named), run on a cart at a seat station S claims (S's log at era 1)
// while a page apply holds S's applied row (store.LockStationForApplyTx),
// waits for that row holding no lock on the cart: another transaction takes
// the cart's row NOWAIT. A page counting the cart then gets it, and the two
// wait for each other in the house order, station rows then bins, never in a
// cycle. Each door commits once the page ends, the cart's stored count its
// fold. The doors in packages this one cannot import keep the same pin on
// DeclaresAfterTheStation: a hand, a home's clear, a booked CLEAR, a capture's.
func TestDeclaration_EveryDoorAtCoreWaitsForTheStationBeforeItHoldsTheCart(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	const station = "edge-doors.line"
	seat := ownedSeat(t, db, "DOORS-SEAT", station)
	setApplied(t, db, station, 1, 4)
	count := func(n int) *int { return &n }
	asked := func(t *testing.T, b *bins.Bin) int64 {
		t.Helper()
		o := createAskingTestOrder(t, db, sd.LineNode.ID)
		testdb.ReserveBin(t, db, o.ID, b.ID)
		return o.ID
	}
	for _, d := range []struct {
		name string
		door func(t *testing.T, b *bins.Bin) func() error
	}{
		{"ClearForReuse", func(_ *testing.T, b *bins.Bin) func() error {
			return func() error { _, err := manifest.ClearForReuse(b.ID, nil, protocol.DeclaredByPerson); return err }
		}},
		{"SetFromTemplate", func(_ *testing.T, b *bins.Bin) func() error {
			return func() error {
				_, err := manifest.SetFromTemplate(b.ID, sd.Payload.Code, count(30), protocol.DeclaredByLifecycle)
				return err
			}
		}},
		{"Confirm", func(_ *testing.T, b *bins.Bin) func() error {
			return func() error { return manifest.Confirm(b.ID, "") }
		}},
		{"RecordProducedBin", func(_ *testing.T, b *bins.Bin) func() error {
			return func() error {
				return manifest.RecordProducedBin(b.ID, `{"items":[]}`, sd.Payload.Code, 30, "", nil, nil)
			}
		}},
		{"ReplaceAtLine", func(_ *testing.T, b *bins.Bin) func() error {
			declared := int64(30)
			return func() error {
				_, _, err := manifest.ReplaceAtLine(b.ID, `{"items":[]}`, sd.Payload.Code, &declared, Beside{})
				return err
			}
		}},
		{"Unconfirm", func(_ *testing.T, b *bins.Bin) func() error {
			return func() error { return manifest.Unconfirm(b.ID) }
		}},
		{"ClearAndClaim", func(t *testing.T, b *bins.Bin) func() error {
			o := asked(t, b)
			return func() error { return manifest.ClearAndClaim(b.ID, o) }
		}},
		{"SyncUOPAndClaim", func(t *testing.T, b *bins.Bin) func() error {
			o := asked(t, b)
			return func() error { return manifest.SyncUOPAndClaim(b.ID, o, 12) }
		}},
		{"ClaimForDispatch", func(t *testing.T, b *bins.Bin) func() error {
			o := createAskingTestOrder(t, db, sd.LineNode.ID)
			return func() error { return manifest.ClaimForDispatch(b.ID, o.ID, count(12)) }
		}},
		{"SyncOrClearForReleased", func(t *testing.T, b *bins.Bin) func() error {
			o := createTestOrder(t, db, sd.StorageNode.ID)
			claimBinForTest(t, db, b.ID, o.ID)
			return func() error {
				return manifest.SyncOrClearForReleased(b.ID, o.ID, count(12), protocol.DispositionReleasePartial, "operator")
			}
		}},
		{"RecordCount", func(_ *testing.T, b *bins.Bin) func() error {
			return func() error { _, err := binSvc.RecordCount(b, 12, "counter"); return err }
		}},
	} {
		t.Run(d.name, func(t *testing.T) {
			b := createTestBin(t, db, seat.ID, "BIN-DOOR-"+strings.ToUpper(d.name), "PART-A", 20)
			if err := testdb.DeclaresAfterTheStation(t, db, station, b.ID, d.name, d.door(t, b)); err != nil {
				t.Errorf("%s after the page: %v", d.name, err)
			}
			f, err := stationlog.Fold(db.DB, b.ID)
			testutil.MustNoErr(t, err, "fold the cart")
			if stored := binRemaining(t, db, b.ID); !f.Declared || stored != f.Count {
				t.Errorf("%s stored %d on a cart that folds to %+v: one bin, two counts", d.name, stored, f)
			}
		})
	}
}

// TestLoopFolds_ABinPartWayThroughAPageIsNotNamed: cart A (40) stands at a
// seat of a station on the log while a page of two draws on it is applied. The
// page has written A's verdicts and its count and holds bin_declarations when
// the bins' folds are read: the read has A's stored count and waits for its
// declarations, and the page commits under it. The read is one snapshot, so A
// is 40 by both counts, or 38 by both, and never named.
func TestLoopFolds_ABinPartWayThroughAPageIsNotNamed(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const station = "edge-midpage.line"
	seat := ownedSeat(t, db, "MIDPAGE-SEAT", station)
	setApplied(t, db, station, 1, 0)
	a := createTestBin(t, db, sd.StorageNode.ID, "BIN-MIDPAGE", "PART-A", 20)
	_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
	testutil.MustNoErr(t, err, "A set down at the seat by hand")
	_, err = binSvc.RecordCount(placedBinAt(t, db, a.ID), 40, "counter")
	testutil.MustNoErr(t, err, "A counted at 40")
	type read struct {
		folds map[int64]stationlog.Folded
		apart []stationlog.CountApart
		err   error
	}
	got := make(chan read, 1)
	page := stationlog.DecodePage(station, logPageOf(t, seat, a.ID, placementsOf(t, db, a.ID)[0].Seq, 1,
		[]stationRow{{kind: stationlog.KindDraw}, {kind: stationlog.KindDraw}}))
	res, err := db.ApplyLogPage(page, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`LOCK TABLE bin_declarations IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		go func() {
			folds, apart, err := db.LoopFolds()
			got <- read{folds, apart, err}
		}()
		waitWaiting(t, db, 1, "the bins' folds")
		return nil
	})
	testutil.MustNoErr(t, err, "apply the page")
	if res.Outcome != stationlog.Stored {
		t.Fatalf("the page: %+v, want stored", res)
	}
	r := <-got
	testutil.MustNoErr(t, r.err, "the bins' folds")
	if n := r.folds[a.ID].Count; len(r.apart) != 0 || n != 40 {
		t.Errorf("read while the page was applied, A folds to %d and the bins named are %+v; want 40, as it was stored, and none", n, r.apart)
	}
	folds, apart, err := db.LoopFolds()
	testutil.MustNoErr(t, err, "the bins' folds after the page")
	if n := folds[a.ID].Count; len(apart) != 0 || n != 38 || binRemaining(t, db, a.ID) != 38 {
		t.Errorf("after the page A folds to %d and the bins named are %+v; want 38, as stored, and none", n, apart)
	}
}

// TestDeclaration_ACountAtCoreAndACountedPageNeverDeadlock: a count at Core
// (30) of cart X (40), set down at a seat of a station born on the log, and a
// counted page of the station's draws on X, three ways, each on its own
// station: the page holds the station first and the count arrives; the count
// holds it first and the page arrives; both start 200 times, the page 0-7 ms
// behind. Neither errs (a deadlock aborts one), and X stands on its fold: at
// 30 from the page's last row, or below the page's rows with its draws on top.
//
// cost: 200 rounds, about 20 s alone: a deadlock between the two is a race,
// whose orders the two held interleavings cannot show.
func TestDeclaration_ACountAtCoreAndACountedPageNeverDeadlock(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const rounds = 200
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true, Count: 40}
	type world struct {
		station        string
		seat           *nodes.Node
		x, landed, row int64
	}
	newWorld := func(t *testing.T, name string) *world {
		t.Helper()
		w := &world{station: "edge-" + strings.ToLower(name) + ".line", row: 1}
		w.seat = ownedSeat(t, db, name+"-SEAT", w.station)
		setApplied(t, db, w.station, 1, 0)
		w.x = createTestBin(t, db, sd.StorageNode.ID, "BIN-"+name, "PART-A", 40).ID
		_, err := binSvc.MoveByHand(placedBinAt(t, db, w.x), w.seat.ID)
		testutil.MustNoErr(t, err, "X set down at the seat by hand")
		w.landed = placementsOf(t, db, w.x)[0].Seq
		return w
	}
	// pageOf is w's next n rows, draws on X, as a page Core counts.
	pageOf := func(t *testing.T, w *world, n int) stationlog.Page {
		t.Helper()
		p := protocol.LogPage{Era: 1, First: w.row}
		for id := w.row; id < w.row+int64(n); id++ {
			body, err := json.Marshal(map[string]any{"seat": 1, "node": w.seat.Name, "rule": protocol.CountRuleVersion,
				"in": in, "out": protocol.Stroke(in), "cart": w.x, "told": w.landed})
			testutil.MustNoErr(t, err, "a draw")
			row, err := json.Marshal(protocol.LogRow{ID: id, Kind: stationlog.KindDraw, Body: body})
			testutil.MustNoErr(t, err, "a row")
			p.Rows = append(p.Rows, row)
		}
		w.row += int64(n)
		return stationlog.DecodePage(w.station, p)
	}
	apply := func(p stationlog.Page) error {
		res, err := db.ApplyLogPage(p, nil)
		if err == nil && res.Outcome != stationlog.Stored {
			err = fmt.Errorf("the page at row %d was %s at applied row %d", p.First, res.Outcome, res.Applied)
		}
		return err
	}
	countX := func(w *world) error {
		b, err := db.GetBin(w.x)
		if err == nil {
			_, err = binSvc.RecordCount(b, 30, "counter")
		}
		return err
	}
	// settled checks X after a count and page p, and reports whether the
	// count came after the page.
	settled := func(t *testing.T, w *world, what string, p stationlog.Page) bool {
		t.Helper()
		last := p.First + int64(p.Len()) - 1
		f, err := stationlog.Fold(db.DB, w.x)
		testutil.MustNoErr(t, err, what+": fold X")
		got := binRemaining(t, db, w.x)
		after := f.From.Anchor == last && got == 30
		before := f.From.Anchor == p.First-1 && got == 30-p.Len()
		if (!after && !before) || f.Count != got || f.From.Station != w.station || f.From.Edge {
			t.Fatalf("%s: X counts %d and folds to %+v: want the count at Core anchored at %s's row %d at 30, "+
				"or at row %d with the page's %d draws after it", what, got, f, w.station, last, p.First-1, p.Len())
		}
		return after
	}
	third := func(t *testing.T) (*sql.Tx, int) {
		t.Helper()
		tx, err := db.Begin()
		testutil.MustNoErr(t, err, "begin the third transaction")
		var pid int
		testutil.MustNoErr(t, tx.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid), "its backend")
		return tx, pid
	}

	t.Run("the page holds the station first", func(t *testing.T) {
		w := newWorld(t, "PAGEFIRST")
		p := pageOf(t, w, 3)
		blocker, pid := third(t)
		defer blocker.Rollback()
		_, err := blocker.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ($1, 1, $2, 'reading', '{}')`,
			w.station, p.First)
		testutil.MustNoErr(t, err, "the third transaction writes the page's first row")
		paged, counted := make(chan error, 1), make(chan error, 1)
		go func() { paged <- apply(p) }()
		waitBlockedOn(t, db, pid, "the page")
		go func() { counted <- countX(w) }()
		waitWaiting(t, db, 2, "the count at Core")
		testutil.MustNoErr(t, blocker.Rollback(), "the third transaction ends")
		pageErr, countErr := <-paged, <-counted
		if pageErr != nil || countErr != nil {
			t.Fatalf("the page: %v; the count at Core: %v", pageErr, countErr)
		}
		if !settled(t, w, "the page first", p) {
			t.Errorf("the count at Core made after the page is anchored below the page's rows")
		}
	})

	t.Run("the count holds the station first", func(t *testing.T) {
		w := newWorld(t, "COUNTFIRST")
		p := pageOf(t, w, 3)
		blocker, pid := third(t)
		defer blocker.Rollback()
		_, err := blocker.Exec(`SELECT 1 FROM bins WHERE id = $1 FOR UPDATE`, w.x)
		testutil.MustNoErr(t, err, "the third transaction locks X")
		paged, counted := make(chan error, 1), make(chan error, 1)
		go func() { counted <- countX(w) }()
		waitBlockedOn(t, db, pid, "the count at Core")
		go func() { paged <- apply(p) }()
		waitWaiting(t, db, 2, "the page")
		testutil.MustNoErr(t, blocker.Rollback(), "the third transaction ends")
		pageErr, countErr := <-paged, <-counted
		if pageErr != nil || countErr != nil {
			t.Fatalf("the page: %v; the count at Core: %v", pageErr, countErr)
		}
		if settled(t, w, "the count first", p) {
			t.Errorf("the count at Core made before the page is anchored at the page's last row")
		}
	})

	t.Run("both together", func(t *testing.T) {
		w := newWorld(t, "TOGETHER")
		// lag holds the page back 0-7 ms, so the count, which reads the bin
		// and its payload before it begins, reaches the station first in
		// some rounds and second in others.
		lag := func(i int) time.Duration { return time.Duration(i%8) * time.Millisecond }
		came := map[bool]int{}
		for i := range rounds {
			p := pageOf(t, w, 1+i%3)
			var (
				wg                sync.WaitGroup
				pageErr, countErr error
			)
			start := make(chan struct{})
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				time.Sleep(lag(i))
				pageErr = apply(p)
			}()
			go func() {
				defer wg.Done()
				<-start
				countErr = countX(w)
			}()
			close(start)
			wg.Wait()
			if pageErr != nil || countErr != nil {
				t.Fatalf("round %d: the page: %v; the count at Core: %v", i, pageErr, countErr)
			}
			came[settled(t, w, fmt.Sprintf("round %d", i), p)]++
		}
		t.Logf("of %d rounds, the count came after the page %d times, before it %d", rounds, came[true], came[false])
	})
}

// TestConfirmClaim_ACutoverRowAtOrAboveAnEraCloseIsStillTheStationsCutover:
// a station that sent bin deltas, whose era 1 Core closed before row 3 (era 2
// named). The claim lifting A applies the Material page's count of 10 at its
// row, row 3 of era 2 (not held yet, taken on the order's word), only where
// the station counts from its log there. A cutover row below the close (era
// 1's row 1) or at it (era 1's row 3, a row the restored file lost) is the
// station's cutover (stationlog.CountsSQL, as cutoverAt reads it), and the
// count stands at its row; with no cutover row the station, having sent bin
// deltas, has none, and the claim declares at Core, a new generation announced.
func TestConfirmClaim_ACutoverRowAtOrAboveAnEraCloseIsStillTheStationsCutover(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	for i, c := range []struct {
		name  string
		rows  []string // era 1's rows from row 1; Core closed era 1 before row 3
		atRow bool
	}{
		{"a cutover row below the close", []string{"cutover", "draw", "draw"}, true},
		{"a cutover row at the close", []string{"draw", "draw", "cutover"}, true},
		{"no cutover row", []string{"draw", "draw", "draw"}, false},
	} {
		station := fmt.Sprintf("edge-closedcutover-%d.line", i)
		seat := ownedSeat(t, db, fmt.Sprintf("CLOSEDCUTOVER-%d", i), station)
		setApplied(t, db, station, 1, 0)
		a := createTestBin(t, db, sd.StorageNode.ID, fmt.Sprintf("BIN-CLOSEDCUTOVER-%d", i), "PART-A", 20)
		_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
		testutil.MustNoErr(t, err, c.name+": A set down at the seat by hand")
		landed := placementsOf(t, db, a.ID)[0].Seq
		_, err = db.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq)
			VALUES ($1, $2, $3, 1, 1)`, station, protocol.InvDeltaScopeBin, fmt.Sprint(a.ID))
		testutil.MustNoErr(t, err, c.name+": a bin delta Core applied")
		logAt(t, db, station, seat, a.ID, landed, 1, c.rows...)
		_, err = db.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id, next_era)
			VALUES ($1, 1, 3, 3, 2)`, station)
		testutil.MustNoErr(t, err, c.name+": close era 1 before row 3")
		order := createAskingTestOrder(t, db, sd.LineNode.ID)
		testdb.ReserveBin(t, db, order.ID, a.ID)
		epoch, announced := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))
		n := 10
		tx, err := db.Begin()
		testutil.MustNoErr(t, err, c.name+": begin the claim")
		testutil.MustNoErr(t, audit.LockAnchorsTx(tx, a.ID), c.name+": lock A's station")
		testutil.MustNoErr(t, manifest.ConfirmClaimAtLogRowTx(tx, a.ID, order.ID, &n, &LogAnchor{Station: station, Era: 2, ID: 3}),
			c.name+": the claim")
		testutil.MustNoErr(t, tx.Commit(), c.name+": commit the claim")
		f, err := stationlog.Fold(db.DB, a.ID)
		testutil.MustNoErr(t, err, c.name+": fold A")
		got, adj := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))
		atRow := got == epoch && adj == announced && f.From.Edge && f.From.Station == station && f.From.Era == 2 &&
			f.From.Anchor == 3 && f.From.Count == 10
		atCore := got != epoch && adj == announced+1 && !f.From.Edge && f.From.Count == 10
		if (c.atRow && !atRow) || (!c.atRow && !atCore) {
			t.Errorf("%s: A at epoch %d (was %d), %d announcement(s) (was %d), declared %+v; want the count at "+
				"its row %t (else at Core, a new generation announced once)", c.name, got, epoch, adj, announced, f.From, c.atRow)
		}
	}
}

// d35Station is a station for a D35 case: its seat holding cart A (set down
// by hand at 20), Core's era 1 open, and, when old, a bin delta of A's that
// Core applied (applied net 0 at seq 1), so the station counts by its stream
// until Core holds its cutover row; then rows, one page a row, from row 1:
// cart A's, or other's for the row at other (0 for none).
func d35Station(t *testing.T, db *store.DB, binSvc *BinService, sd *testdb.StandardData, name string, old bool,
	rows []string, at, other int64) (station string, a *bins.Bin) {
	t.Helper()
	name = strings.NewReplacer(", ", "-", " ", "-").Replace(name)
	station = "edge-d35-" + name + ".line"
	seat := ownedSeat(t, db, "D35-"+strings.ToUpper(name), station)
	setApplied(t, db, station, 1, 0)
	a = createTestBin(t, db, sd.StorageNode.ID, "BIN-D35-"+strings.ToUpper(name), "PART-A", 20)
	_, err := binSvc.MoveByHand(placedBinAt(t, db, a.ID), seat.ID)
	testutil.MustNoErr(t, err, name+": A set down at the seat by hand")
	landed := placementsOf(t, db, a.ID)[0].Seq
	if old {
		_, err := db.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_net)
			VALUES ($1, $2, $3, $4, 1, 0)`, station, protocol.InvDeltaScopeBin, fmt.Sprint(a.ID), binEpoch(t, db, a.ID))
		testutil.MustNoErr(t, err, name+": a bin delta Core applied")
	}
	for j, kind := range rows {
		cart := a.ID
		if int64(j+1) == at && other >= 0 {
			cart = other
		}
		logAt(t, db, station, seat, cart, landed, int64(j+1), kind)
	}
	return station, placedBinAt(t, db, a.ID)
}

// d35Cases are where a count at row 3 of a station's log stands there (D35):
// the station counts from its log at the row (no cutover row, whether or not
// its uid sent bin deltas, or the row above its cutover row) and, for a
// RELEASE, the row names the cart. Elsewhere it takes the path of a count Core
// cannot place in the log: the row is below the cutover row, or the RELEASE's
// row names another cart or none.
var d35Cases = []struct {
	name    string
	old     bool
	rows    []string // the rows Core holds from row 1; row 3, blank here, is the count's
	other   int64    // the cart row 3 names: -1 for A, 0 for none, else another
	release bool     // the case is a RELEASE's only (the count door's row is its head)
	atRow   bool
}{
	{"born on the log", false, []string{"draw", "draw", "", "draw", "draw"}, -1, false, true},
	{"above the cutover", true, []string{"cutover", "draw", "", "draw", "draw"}, -1, false, true},
	{"bin deltas, no cutover", true, []string{"draw", "draw", "", "draw", "draw"}, -1, false, true},
	{"below the cutover", true, []string{"draw", "draw", "", "draw", "cutover"}, -1, false, false},
	{"the row names another cart", false, []string{"draw", "draw", "", "draw", "draw"}, 999999, true, false},
	{"the row names no cart", false, []string{"draw", "draw", "", "draw", "draw"}, 0, true, false},
}

// TestRelease_AtItsLogRowOnlyWhereItsStationCountsFromItsLog: a release of
// cart A, 10 parts left, from a station that names its RELEASE's row, row 3
// of era 1, and no stream position, with rows 1-5 held at Core (d35Cases).
// Where the station counts from its log at the row, the count is declared
// there: A's generation kept, nothing announced, A written at 8, the two
// strokes after the row kept once. Elsewhere the release bumps, as one with
// no fence does: a new generation announced once, A written at 10.
func TestRelease_AtItsLogRowOnlyWhereItsStationCountsFromItsLog(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	for _, c := range d35Cases {
		rows := slices.Clone(c.rows)
		rows[2] = stationlog.KindRelease
		station, a := d35Station(t, db, binSvc, sd, "release-"+c.name, c.old, rows,
			3, c.other)
		order := createTestOrder(t, db, sd.StorageNode.ID)
		claimBinForTest(t, db, a.ID, order.ID)
		epoch, announced := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID))
		n := 10
		testutil.MustNoErr(t, manifest.SyncOrClearForReleasedFenced(a.ID, order.ID, &n, protocol.DispositionReleasePartial,
			"operator", &ReleaseFence{Station: station, Log: &LogAnchor{Station: station, Era: 1, ID: 3}}),
			c.name+": the release")
		got, adj, written := binEpoch(t, db, a.ID), len(outboxAdjustments(t, db, a.ID)), binRemaining(t, db, a.ID)
		if c.atRow && (got != epoch || adj != announced || written != 8) {
			t.Errorf("%s: the release left A at %d, epoch %d (was %d), %d announcement(s) (was %d); want 8, at its "+
				"row with no new generation", c.name, written, got, epoch, adj, announced)
		}
		if !c.atRow && (got != epoch+1 || adj != announced+1 || written != 10) {
			t.Errorf("%s: the release left A at %d, epoch %d (was %d), %d announcement(s) (was %d); want 10, "+
				"a new generation announced once: the station does not count from its log at row 3",
				c.name, written, got, epoch, adj, announced)
		}
	}
}

// TestRecordCount_AtItsLogRowOnlyWhereItsStationCountsFromItsLog: the line's
// count door's count of cart A, 30, from a station whose head was row 3 of
// era 1, with rows 1-5 held at Core (d35Cases; the door's row is its head,
// any row, so the RELEASE-only cases do not apply). Where the station counts
// from its log at the row, the count stands there: A written at 28, the two
// strokes after the row kept once, the station's reply with no stream fence.
// Elsewhere it is anchored at the row and stands at none: A written at 30 as
// stated, the station's reply fenced at its cursor. Neither ends A's
// generation.
func TestRecordCount_AtItsLogRowOnlyWhereItsStationCountsFromItsLog(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	for _, c := range d35Cases {
		if c.release {
			continue
		}
		rows := slices.Clone(c.rows)
		rows[2] = stationlog.KindDraw
		station, a := d35Station(t, db, binSvc, sd, "count-"+c.name, c.old, rows, 3, -1)
		epoch := binEpoch(t, db, a.ID)
		res, err := binSvc.RecordCountAtLogRow(a, 30, "edge-operator", &LogAnchor{Station: station, Era: 1, ID: 3}, nil)
		testutil.MustNoErr(t, err, c.name+": the count")
		net, _, _ := res.FenceFor(station)
		written := binRemaining(t, db, a.ID)
		if c.atRow && (written != 28 || net != nil) {
			t.Errorf("%s: the count wrote A at %d, its reply fenced %t; want 28 at its row, unfenced",
				c.name, written, net != nil)
		}
		if !c.atRow && (written != 30 || net == nil) {
			t.Errorf("%s: the count wrote A at %d, its reply fenced %t; want 30 as stated, fenced at the station's "+
				"cursor: the station does not count from its log at row 3", c.name, written, net != nil)
		}
		if got := binEpoch(t, db, a.ID); got != epoch {
			t.Errorf("%s: the count left A at epoch %d, want %d", c.name, got, epoch)
		}
	}
}
