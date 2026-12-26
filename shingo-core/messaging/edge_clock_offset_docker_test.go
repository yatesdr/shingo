//go:build docker

package messaging

import (
	"bytes"
	"database/sql"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
)

func storedClockOffsetMS(t *testing.T, db *store.DB, uid string) sql.NullInt64 {
	t.Helper()
	var ms sql.NullInt64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT clock_offset_ms FROM edge_registry WHERE station_uid = $1`, uid).Scan(&ms),
		"read the stored clock offset")
	return ms
}

// TestHeartbeat_RecordsTheEdgesClockOffset: Core keeps each Edge's clock offset
// as the Edge measured it, whatever the heartbeat waited on its way; a heartbeat
// with no reading leaves the last one, and its ts is none. A ts further ahead
// than the reading is the exception: no wait makes one, so the clock was set
// forward since, and an Edge that far ahead drops Core's answers as expired and
// measures nothing.
func TestHeartbeat_RecordsTheEdgesClockOffset(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const uid = "stn-clock"
	_, err := db.IntroduceEdge(uid, "host-clock", "v-test")
	testutil.MustNoErr(t, err, "introduce edge")
	svc := NewCoreDataService(db, &captureResponder{}, service.EpochAnnounce{})
	ms := func(n int64) *int64 { return &n }
	for _, c := range []struct {
		say      string
		ts       time.Duration // the envelope's, from Core's clock as it lands
		reading  *int64
		from, to int64 // the offset kept; both -1 for none
	}{
		{"no reading, its ts 12 s ahead", 12 * time.Second, nil, -1, -1},
		{"no reading, 31 s on its way", -31 * time.Second, nil, -1, -1},
		{"a reading, 31 s on its way", -31 * time.Second, ms(300), 300, 300},
		{"no reading, 31 s on its way, after one", -31 * time.Second, nil, 300, 300},
		{"an Edge 12 s behind, 31 s on its way", -43 * time.Second, ms(-12000), -12000, -12000},
		{"a clock set 6 minutes forward since the reading", 6 * time.Minute, ms(300), 359000, 360000},
		{"the next reading", 0, ms(300), 300, 300},
	} {
		env := ticksEnv(uid)
		env.Timestamp = clock.Now().Add(c.ts)
		svc.HandleEdgeHeartbeat(env, &protocol.EdgeHeartbeat{ClockOffsetMS: c.reading})
		got := storedClockOffsetMS(t, db, uid)
		if none := c.from == -1; none == got.Valid || got.Int64 < c.from && !none || got.Int64 > c.to && !none {
			t.Errorf("%s: Core keeps %v ms, want %d to %d (-1 for none)", c.say, got, c.from, c.to)
		}
	}
}

// nextPlacementStamp is the stamp Core's next placement draws.
func nextPlacementStamp(t *testing.T, db *store.DB) int64 {
	t.Helper()
	var next int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT nextval('bin_placement_seq')`).Scan(&next), "draw a stamp")
	return next
}

// TestHeartbeat_AStampPastTheSequenceMovesItUp: an Edge's heartbeat names the
// highest placement stamp its seats have bound (EdgeHeartbeat.PlacedSeqHigh);
// a Core whose sequence is behind it (restored from a backup) moves the
// sequence up to it and says so, so its next landing outranks every stamp the
// seats hold. A stamp the sequence has passed, and an Edge older than the
// field (none), move nothing and say nothing. The registry keeps the highest
// stamp named (edge_registry.placed_seq_high), which a boot reads.
// serial: captures the process's log output, which a parallel test would write into
func TestHeartbeat_AStampPastTheSequenceMovesItUp(t *testing.T) {
	db := testdb.Open(t)
	const uid = "stn-stamp"
	_, err := db.IntroduceEdge(uid, "host-stamp", "v-test")
	testutil.MustNoErr(t, err, "introduce edge")
	svc := NewCoreDataService(db, &captureResponder{}, service.EpochAnnounce{})
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	_, err = db.DB.Exec(`SELECT setval('bin_placement_seq', 10)`)
	testutil.MustNoErr(t, err, "a Core restored to stamp 10")
	svc.HandleEdgeHeartbeat(ticksEnv(uid), &protocol.EdgeHeartbeat{PlacedSeqHigh: 50})
	if next := nextPlacementStamp(t, db); next != 51 {
		t.Errorf("an Edge holding stamp 50 beside a sequence at 10: the next stamp is %d, want 51", next)
	}
	if !strings.Contains(logged.String(), "stn-stamp holds placement stamp 50") {
		t.Errorf("the move was not said; the log reads %q", logged.String())
	}

	logged.Reset()
	for _, high := range []int64{20, 0} {
		svc.HandleEdgeHeartbeat(ticksEnv(uid), &protocol.EdgeHeartbeat{PlacedSeqHigh: high})
	}
	if next := nextPlacementStamp(t, db); next != 52 {
		t.Errorf("stamps behind the sequence, and none: the next stamp is %d, want 52", next)
	}
	if strings.Contains(logged.String(), "placement stamp") {
		t.Errorf("a heartbeat that moved nothing said %q", logged.String())
	}
	var kept sql.NullInt64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT placed_seq_high FROM edge_registry WHERE station_uid = $1`, uid).Scan(&kept),
		"the registry's told stamp")
	if !kept.Valid || kept.Int64 != 50 {
		t.Errorf("after heartbeats naming 50, 20 and none the registry keeps told stamp %v, want 50, the highest, for a boot to read", kept)
	}
}
