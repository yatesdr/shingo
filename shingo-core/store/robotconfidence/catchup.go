package robotconfidence

import (
	"database/sql"
	"fmt"
	"runtime/debug"
	"time"
)

// Catch-up: making the roll-up survive a Core that restarts often. The
// question is not "have 24 hours passed in this process" but "is there a
// completed day with samples and no aggregates", answered from the database,
// so a short ticker and a boot pass converge on it whatever the restart
// cadence, and a day missed for any reason (the database down, a crash
// mid-run) is picked up on the next pass. The upserts make a redundant pass
// free.
// PIN: TestCatchUp_RollsUpADayNoTickerWouldHaveReached

// PendingDays returns the completed days inside the retention window that have
// raw samples and no roll-up, oldest first. Today is left out (still
// accumulating), and the window stops at retentionDays (a dropped partition
// cannot be rolled up). Done is the plant row, which RollUp writes last and
// unconditionally, so it is there when every table RollUp writes landed and
// absent when a run died partway, and a day rolled up before an aggregate
// table existed comes back to fill it. Checking every table would re-roll a
// day with no lane-snapped samples on every pass.
// PIN: TestPendingDays_ADayMissingItsPlantRowIsNotDone
// PIN: TestCatchUp_RefillsAggregatesAddedAfterAnEarlierRollUp
func PendingDays(db *sql.DB, now time.Time, retentionDays int) ([]time.Time, error) {
	today := dayKey(now)
	var out []time.Time
	for i := retentionDays; i >= 1; i-- {
		day := today.AddDate(0, 0, -i)

		var done bool
		if err := db.QueryRow(
			`SELECT EXISTS (SELECT 1 FROM plant_confidence_daily WHERE day = $1)`, day).
			Scan(&done); err != nil {
			return nil, fmt.Errorf("check rolled-up day %s: %w", day.Format("2006-01-02"), err)
		}
		if done {
			continue
		}

		// Only days that actually have raw samples. Without this a fresh
		// install would try to roll up every day of its retention window on
		// every tick, forever, finding nothing each time.
		var has bool
		if err := db.QueryRow(
			`SELECT EXISTS (SELECT 1 FROM `+TableSamples+`
			                WHERE sampled_at >= $1 AND sampled_at < $2)`,
			day, day.AddDate(0, 0, 1)).Scan(&has); err != nil {
			return nil, fmt.Errorf("check samples for %s: %w", day.Format("2006-01-02"), err)
		}
		if has {
			out = append(out, day)
		}
	}
	return out, nil
}

// CatchUp rolls up every pending day, oldest first, so results come in day
// order; order changes no figure, as each day's baseline reads the raw samples
// over its own trailing window. A failure on one day does not abandon the
// rest: the error is returned beside the successful results, so a single
// unreadable day does not block every later one. A panic is a failure like any
// other (rollUpDay).
func CatchUp(db *sql.DB, now time.Time, retentionDays int, cfg RollUpConfig) ([]RollUpResult, error) {
	days, err := PendingDays(db, now, retentionDays)
	if err != nil {
		return nil, err
	}
	var out []RollUpResult
	var firstErr error
	for _, day := range days {
		res, err := rollUpDay(db, day, cfg)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("roll up %s: %w", day.Format("2006-01-02"), err)
			}
			continue
		}
		out = append(out, res)
	}
	return out, firstErr
}

// rollUpDay is RollUp with a panic returned as the day's error, stack included.
// Core runs the catch-up on a goroutine of its own, at boot and hourly, so a
// panic let through stops order dispatch over a statistic, and the day is still
// pending at the next boot, which panics again.
// PIN: TestCatchUp_APanicOnOneDayIsThatDaysError
func rollUpDay(db *sql.DB, day time.Time, cfg RollUpConfig) (res RollUpResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("PANIC: %v\n%s", r, debug.Stack())
		}
	}()
	return RollUp(db, day, cfg)
}
