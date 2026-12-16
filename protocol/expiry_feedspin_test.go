package protocol

import (
	"encoding/json"
	"testing"
	"time"

	"shingo/protocol/testutil"
)

// expiry_feedspin_test.go — the heartbeat and ack lifetime at the envelope end;
// the TTL table itself is TestDataTTLForSubjects'.

// TestFeedsPin_HeartbeatAndAckTTL pins, for the heartbeat and register pairs,
// the lifetime the sender stamps on the envelope and what the ingestor does with
// a copy two minutes late: inside the 5-minute budget, so it is dispatched.
// Not parallel: a drop bumps the process-wide ExpiredDrops counter that
// TestIngestor_ExpiredDropIsCounted measures by difference.
//
// Scar: while the heartbeat pair carried 90 s, a Pi whose clock was off by 90 s
// silently lost its acks or its heartbeats (the TTL is also the clock skew a
// station tolerates), and a copy two minutes late was dropped.
func TestFeedsPin_HeartbeatAndAckTTL(t *testing.T) {
	const late = 2 * time.Minute
	for _, subject := range []string{
		SubjectEdgeHeartbeat, SubjectEdgeHeartbeatAck, SubjectEdgeRegister, SubjectEdgeRegistered,
	} {
		const ttl = 5 * time.Minute
		env, err := NewDataEnvelope(subject, Address{Role: RoleEdge, Station: "edge.test"}, Address{Role: RoleCore}, struct{}{})
		if err != nil {
			t.Fatalf("NewDataEnvelope(%s): %v", subject, err)
		}
		if got := env.ExpiresAt.Sub(env.Timestamp); got != ttl {
			t.Errorf("%s stamped lifetime = %v, want %v", subject, got, ttl)
		}
		if !dispatchedAfter(t, subject, late) {
			t.Errorf("%s %v late was not dispatched; its %v lifetime covers it", subject, late, ttl)
		}
	}
}

// agedEnvelope builds a real data envelope for subject and then ages it: both
// timestamps move back by age, the way an envelope stamped at enqueue looks
// when it reaches Core `age` later. A zero expiry stays zero.
func agedEnvelope(t *testing.T, subject string, age time.Duration) []byte {
	t.Helper()
	env, err := NewDataEnvelope(subject,
		Address{Role: RoleEdge, Station: "stn-test"}, Address{Role: RoleCore}, struct{}{})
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

// dispatchedAfter reports whether the ingestor dispatches subject's envelope
// reaching it age after the sender stamped it (agedEnvelope).
func dispatchedAfter(t *testing.T, subject string, age time.Duration) bool {
	t.Helper()
	ing := NewIngestor(nil)
	got := false
	ing.Dispatch = func(*Envelope) { got = true }
	ing.HandleRaw(agedEnvelope(t, subject, age))
	return got
}
