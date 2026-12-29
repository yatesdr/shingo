//go:build docker

package robotconfidence_test

import (
	"database/sql"
	"math"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/store"
	"shingocore/store/robotconfidence"
)

// The scheduler's guards: when the roll-up runs is answered from the database,
// not from a timer in the process (catchup.go).

// TestCatchUp_RollsUpADayNoTickerWouldHaveReached: a day's samples land, Core
// restarts before any timer could have fired, and the aggregates are written.
//
// Scar: the roll-up hung off a 24-hour ticker started at boot, while
// Springfield's Core restarted fifteen times in seven days, about every eleven
// hours: the ticker never fired, the aggregates stayed empty, the raw rows
// behind them expired at fourteen days, and every unit test passed.
func TestCatchUp_RollsUpADayNoTickerWouldHaveReached(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	addSegment(t, db, "area-a", "SEG", 0, 0, 10, 0)

	yesterday := testDay.AddDate(0, 0, -1)
	insert(t, db,
		sample("AMR-01", yesterday.Add(9*time.Hour), 0.90, 5, 0, 1),
		sample("AMR-02", yesterday.Add(9*time.Hour+time.Minute), 0.80, 6, 0, 1),
	)

	// No ticker ever fired; this is the boot pass on a fresh process.
	results, err := robotconfidence.CatchUp(db.DB, testDay, 14, rollUpCfg())
	testutil.MustNoErr(t, err, "catch up")
	if len(results) != 1 {
		t.Fatalf("rolled up %d days, want 1", len(results))
	}

	var rows int
	testutil.MustNoErr(t, db.QueryRow(
		`SELECT count(*) FROM lane_confidence_daily WHERE day=$1`, yesterday).Scan(&rows), "count")
	if rows != 1 {
		t.Errorf("segment rows for the caught-up day = %d, want 1", rows)
	}
}

// TestCatchUp_ProcessesBacklogOldestFirst: a backlog of missed days is rolled
// up oldest first, so the results come in day order.
func TestCatchUp_ProcessesBacklogOldestFirst(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	addSegment(t, db, "area-a", "SEG", 0, 0, 10, 0)

	for i := 3; i >= 1; i-- {
		day := testDay.AddDate(0, 0, -i)
		insert(t, db,
			sample("AMR-01", day.Add(9*time.Hour), 0.90, 5, 0, 1),
			sample("AMR-02", day.Add(9*time.Hour+time.Minute), 0.80, 6, 0, 1),
		)
	}

	results, err := robotconfidence.CatchUp(db.DB, testDay, 14, rollUpCfg())
	testutil.MustNoErr(t, err, "catch up")
	if len(results) != 3 {
		t.Fatalf("rolled up %d days, want 3", len(results))
	}
	for i := 1; i < len(results); i++ {
		if !results[i-1].Day.Before(results[i].Day) {
			t.Errorf("results are not oldest-first: %s came before %s",
				results[i-1].Day.Format("2006-01-02"), results[i].Day.Format("2006-01-02"))
		}
	}
}

// The pass runs hourly and at every boot, so it must be nearly free when there
// is nothing to do — otherwise a restart storm turns into a query storm.
func TestCatchUp_IsIdempotentAndQuietWhenCaughtUp(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	addSegment(t, db, "area-a", "SEG", 0, 0, 10, 0)

	yesterday := testDay.AddDate(0, 0, -1)
	insert(t, db,
		sample("AMR-01", yesterday.Add(9*time.Hour), 0.90, 5, 0, 1),
		sample("AMR-02", yesterday.Add(9*time.Hour+time.Minute), 0.80, 6, 0, 1),
	)

	if _, err := robotconfidence.CatchUp(db.DB, testDay, 14, rollUpCfg()); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	// Second pass: the day is done, so there is nothing pending.
	again, err := robotconfidence.CatchUp(db.DB, testDay, 14, rollUpCfg())
	testutil.MustNoErr(t, err, "second pass")
	if len(again) != 0 {
		t.Errorf("second pass rolled up %d days, want 0", len(again))
	}

	var rows int
	db.QueryRow(`SELECT count(*) FROM lane_confidence_daily WHERE day=$1`, yesterday).Scan(&rows)
	if rows != 1 {
		t.Errorf("segment rows after two passes = %d, want 1", rows)
	}
}

// TODAY IS NEVER ROLLED UP. It is still accumulating, and a partial day
// written as though it were complete is indistinguishable from a real one
// afterwards — and, because the row exists, would never be recomputed.
func TestPendingDays_ExcludesToday(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	insert(t, db, sample("AMR-01", testDay.Add(9*time.Hour), 0.90, 5, 0, 1))

	days, err := robotconfidence.PendingDays(db.DB, testDay, 14)
	testutil.MustNoErr(t, err, "pending")
	for _, d := range days {
		if d.Equal(testDay) {
			t.Fatal("today is still accumulating and must never be rolled up")
		}
	}
}

// A fresh install must not try to roll up every day of its retention window
// forever, finding nothing each time.
func TestPendingDays_IgnoresDaysWithNoSamples(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	days, err := robotconfidence.PendingDays(db.DB, testDay, 14)
	testutil.MustNoErr(t, err, "pending")
	if len(days) != 0 {
		t.Errorf("empty database reported %d pending days, want 0", len(days))
	}
}

// Days whose raw partition has already been dropped can never be rolled up —
// there is nothing left to read — so the window must not reach past retention
// and re-ask an unanswerable question on every tick.
func TestPendingDays_StopsAtTheRetentionWindow(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	addSegment(t, db, "area-a", "SEG", 0, 0, 10, 0)

	old := testDay.AddDate(0, 0, -10)
	insert(t, db, sample("AMR-01", old.Add(9*time.Hour), 0.90, 5, 0, 1))

	// Retention of 3 days: the 10-day-old sample is outside it.
	days, err := robotconfidence.PendingDays(db.DB, testDay, 3)
	testutil.MustNoErr(t, err, "pending")
	for _, d := range days {
		if d.Equal(old) {
			t.Error("a day outside the retention window must not be reported pending")
		}
	}
}

// TestPendingDays_ADayMissingItsPlantRowIsNotDone: a run that wrote the robot
// rows and died leaves the day half done; done is the plant row, so the day is
// pending again. Deleting the plant row reproduces that state without
// hand-building rows, since it is the last thing RollUp writes.
func TestPendingDays_ADayMissingItsPlantRowIsNotDone(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	addSegment(t, db, "area-a", "SEG", 0, 0, 10, 0)

	yesterday := testDay.AddDate(0, 0, -1)
	insert(t, db, sample("AMR-01", yesterday.Add(9*time.Hour), 0.90, 5, 0, 1))

	if _, err := robotconfidence.CatchUp(db.DB, testDay, 14, rollUpCfg()); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	// The run died after the robot rows and before the plant row.
	if _, err := db.Exec(`DELETE FROM plant_confidence_daily WHERE day=$1`, yesterday); err != nil {
		t.Fatalf("delete plant row: %v", err)
	}

	days, err := robotconfidence.PendingDays(db.DB, testDay, 14)
	testutil.MustNoErr(t, err, "pending")
	for _, d := range days {
		if d.Equal(yesterday) {
			return // correctly still pending
		}
	}
	t.Fatal("a day whose roll-up did not finish was reported done; its lane and zone rows can never be rebuilt")
}

// TestCatchUp_RefillsAggregatesAddedAfterAnEarlierRollUp: a day rolled up
// before an aggregate table existed has no plant row, so it comes back as
// pending and re-rolls into every table, with nothing deleted by hand.
//
// Scar: done was keyed on robot_confidence_daily, and lane_confidence_daily
// and area_confidence_daily landed after it, so every day already rolled up
// stayed done and the two tables the localization board reads stayed empty.
func TestCatchUp_RefillsAggregatesAddedAfterAnEarlierRollUp(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	addSegment(t, db, "area-a", "SEG", 0, 0, 10, 0)

	yesterday := testDay.AddDate(0, 0, -1)
	insert(t, db, sample("AMR-01", yesterday.Add(9*time.Hour), 0.90, 5, 0, 1))

	if _, err := robotconfidence.CatchUp(db.DB, testDay, 14, rollUpCfg()); err != nil {
		t.Fatalf("first pass: %v", err)
	}

	// Reproduce a day rolled up before the newer tables existed: the robot rows
	// survive, the newer aggregates do not.
	for _, table := range []string{"lane_confidence_daily", "plant_confidence_daily"} {
		if _, err := db.Exec(`DELETE FROM `+table+` WHERE day=$1`, yesterday); err != nil {
			t.Fatalf("clear %s: %v", table, err)
		}
	}

	if _, err := robotconfidence.CatchUp(db.DB, testDay, 14, rollUpCfg()); err != nil {
		t.Fatalf("second pass: %v", err)
	}

	var rows int
	testutil.MustNoErr(t, db.QueryRow(
		`SELECT count(*) FROM lane_confidence_daily WHERE day=$1`, yesterday).Scan(&rows), "count")
	if rows != 1 {
		t.Errorf("lane rows after the backfill pass = %d, want 1 — a table added after the fact never fills", rows)
	}
}

// TestCatchUp_SkipsAStoredInvalidReading: a row stored before the write rule
// refused invalid figures costs the day that one reading, in the day's
// statistics and in the baseline, and nothing else.
func TestCatchUp_SkipsAStoredInvalidReading(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	addSegment(t, db, "area-a", "SEG", 0, 0, 10, 0)

	yesterday := testDay.AddDate(0, 0, -1)
	insert(t, db,
		sample("AMR-01", yesterday.Add(9*time.Hour), 0.90, 5, 0, 1),
		sample("AMR-01", yesterday.Add(10*time.Hour), math.Float64frombits(0x745f656369766564), 5, 0, 1),
		sample("AMR-02", yesterday.Add(11*time.Hour), 0.90, 6, 0, 1),
	)

	results, err := robotconfidence.CatchUp(db.DB, testDay, 14, rollUpCfg())
	testutil.MustNoErr(t, err, "catch up")
	if len(results) != 1 || results[0].SamplesRead != 2 {
		t.Fatalf("results = %v, want one day of 2 samples", results)
	}

	var n int
	var mean float64
	testutil.MustNoErr(t, db.QueryRow(
		`SELECT samples, mean_good FROM lane_confidence_daily WHERE day=$1 AND lane=$2`,
		yesterday, laneOf("SEG")).Scan(&n, &mean), "read lane row")
	if n != 2 || math.Abs(mean-0.90) > 1e-9 {
		t.Errorf("lane row = %d samples, mean %g; want 2 samples, mean 0.9", n, mean)
	}
}

// panicOnDay is a version resolver that panics for one day and resolves the
// rest, standing in for any roll-up defect a day's data can trigger.
type panicOnDay struct {
	store.LaneVersionResolver
	day time.Time
}

func (p panicOnDay) Load(db *sql.DB, from, to time.Time) (robotconfidence.VersionLookup, error) {
	if from.Equal(p.day) {
		panic("resolver broke on this day")
	}
	return p.LaneVersionResolver.Load(db, from, to)
}

// TestCatchUp_APanicOnOneDayIsThatDaysError: CatchUp runs on a goroutine with
// nothing above it, so a panic that escapes it ends Core. It comes back as the
// day's error, the later day is still rolled up, and the failed day stays
// pending.
func TestCatchUp_APanicOnOneDayIsThatDaysError(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	addSegment(t, db, "area-a", "SEG", 0, 0, 10, 0)

	bad, good := testDay.AddDate(0, 0, -2), testDay.AddDate(0, 0, -1)
	for _, day := range []time.Time{bad, good} {
		insert(t, db, sample("AMR-01", day.Add(9*time.Hour), 0.90, 5, 0, 1))
	}

	cfg := rollUpCfg()
	cfg.Versions = panicOnDay{day: bad}
	results, err := robotconfidence.CatchUp(db.DB, testDay, 14, cfg)
	if err == nil || !strings.Contains(err.Error(), "resolver broke on this day") {
		t.Errorf("err = %v, want the panic's text", err)
	}
	if len(results) != 1 || !results[0].Day.Equal(good) {
		t.Errorf("results = %v, want only %s", results, good.Format("2006-01-02"))
	}

	pending, err := robotconfidence.PendingDays(db.DB, testDay, 14)
	testutil.MustNoErr(t, err, "pending days")
	if len(pending) != 1 || !pending[0].Equal(bad) {
		t.Errorf("pending = %v, want only %s", pending, bad.Format("2006-01-02"))
	}
}
