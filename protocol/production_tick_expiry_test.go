package protocol

import (
	"encoding/json"
	"testing"
	"time"

	"shingo/protocol/testutil"
)

// agedEnvelope builds a real data envelope for subject and then ages it: both
// timestamps move back by age, the way an envelope stamped at enqueue looks
// when it reaches Core `age` later. A zero expiry stays zero.
func agedEnvelope(t *testing.T, subject string, age time.Duration) []byte {
	t.Helper()
	env, err := NewDataEnvelope(subject,
		Address{Role: RoleEdge, Station: "stn-test"}, Address{Role: RoleCore},
		map[string]any{"edge_snapshot_id": 1})
	if err != nil {
		t.Fatalf("NewDataEnvelope(%s): %v", subject, err)
	}
	env.Timestamp = env.Timestamp.Add(-age)
	if !env.ExpiresAt.IsZero() {
		env.ExpiresAt = env.ExpiresAt.Add(-age)
	}
	raw, err := json.Marshal(env)
	testutil.MustNoErr(t, err, "marshal")
	return raw
}

func dispatchedAfter(t *testing.T, subject string, age time.Duration) bool {
	t.Helper()
	ing := NewIngestor(nil)
	got := false
	ing.Dispatch = func(*Envelope) { got = true }
	ing.HandleRaw(agedEnvelope(t, subject, age))
	return got
}

// TestProductionTickFeed_LateDelivery holds that the ingestor dispatches a
// production.ticks envelope reaching Core six minutes after the Edge stamped
// it, as after an outage the Edge's counter_snapshots backlog survives. The
// subject is NoExpiry, and Core's unique key on cell_part_events (station_uid,
// edge_snapshot_id, recorded_at) makes a repeat a no-op. It is spelled as the
// wire string, not SubjectProductionTicks, so a renamed constant cannot carry
// the test with it.
//
// Scar: the feed was production.tick, which took the 5-minute data default, so
// a tick late past five minutes died at the header after the Edge had marked it
// sent, and the gap read as a fake stop in MTBF and lost time.
func TestProductionTickFeed_LateDelivery(t *testing.T) {
	// Not parallel: a drop bumps the process-wide ExpiredDrops counter that
	// TestIngestor_ExpiredDropIsCounted measures by difference.
	const late = 6 * time.Minute

	if !dispatchedAfter(t, "production.ticks", late) {
		t.Errorf(`production.ticks %s late was dropped; the feed is NoExpiry`, late)
	}
}
