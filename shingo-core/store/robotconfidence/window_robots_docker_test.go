//go:build docker

package robotconfidence_test

import (
	"testing"
	"time"

	"shingo/protocol/testutil"
)

// The robots count on a lane window.

// TestLaneWindows_RobotsIsTheWidestDayNotASum: the daily rows each count the
// robots that drove the lane that day, and the window reports the widest day,
// not the sum, or a two-robot lane reads as four over a weekend.
//
// Scar: the board carried this field from the start and it read zero on every
// lane, because the window query never selected the column.
func TestLaneWindows_RobotsIsTheWidestDayNotASum(t *testing.T) {
	t.Parallel()
	db := openWithWindow(t)
	addSegment(t, db, "area-a", "LM1-LM2", 0, 0, 10, 0)

	// Day 1: two robots. Day 2: one of them again — same lane, same robot.
	day1, day2 := testDay.AddDate(0, 0, -1), testDay
	insert(t, db,
		sample("AMR-01", day1.Add(1*time.Hour), 0.90, 2, 0, 1),
		sample("AMR-02", day1.Add(2*time.Hour), 0.88, 3, 0, 1),
		sample("AMR-01", day2.Add(1*time.Hour), 0.91, 2, 0, 1),
	)
	if _, err := db.RollUpRobotConfidence(day1, rollUpCfg()); err != nil {
		t.Fatalf("roll-up day 1: %v", err)
	}
	if _, err := db.RollUpRobotConfidence(day2, rollUpCfg()); err != nil {
		t.Fatalf("roll-up day 2: %v", err)
	}

	windows, err := db.LaneWindows(day1, day2.AddDate(0, 0, 1))
	testutil.MustNoErr(t, err, "lane windows")
	w, ok := windows["area-a\x00"+laneOf("LM1-LM2")]
	if !ok {
		t.Fatalf("no window for the lane: %v", windows)
	}
	if w.Robots != 2 {
		t.Errorf("Robots = %d, want 2 (the widest day; the sum would read 3)",
			w.Robots)
	}

	// The per-robot cut reads the same column from lane_robot_confidence_daily,
	// where every row's count is 1 by construction — pinned so a future schema
	// change cannot silently zero it the way the fleet query was zeroed.
	robotWindows, err := db.LaneRobotWindows(day1, day2.AddDate(0, 0, 1), "AMR-01")
	testutil.MustNoErr(t, err, "lane robot windows")
	rw, ok := robotWindows["area-a\x00"+laneOf("LM1-LM2")]
	if !ok {
		t.Fatalf("no robot window for the lane: %v", robotWindows)
	}
	if rw.Robots != 1 {
		t.Errorf("robot window Robots = %d, want 1", rw.Robots)
	}
}
