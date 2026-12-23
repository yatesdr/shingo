package protocol

import (
	"encoding/json"
	"testing"
	"time"
)

// expiry_announce_test.go — what the Edge's ingestor does with a Core→Edge
// message that must arrive, late: the count announcements (UOPAdjustment,
// BinEpochRefresh) and order.staged.

// arrivesLate reports whether an ingestor still dispatches env when it is read
// age after it was built, as if it had sat in Core's outbox or the broker that
// long. Only a stamp that exists moves: an envelope with no exp has nothing to
// age.
func arrivesLate(t *testing.T, env *Envelope, err error, age time.Duration) (dispatched bool) {
	t.Helper()
	if err != nil {
		t.Fatalf("build the envelope: %v", err)
	}
	env.Timestamp = env.Timestamp.Add(-age)
	if !env.ExpiresAt.IsZero() {
		env.ExpiresAt = env.ExpiresAt.Add(-age)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal %s: %v", env.Type, err)
	}
	ing := NewIngestor(nil)
	ing.Dispatch = func(*Envelope) { dispatched = true }
	ing.HandleRaw(raw)
	return dispatched
}

// TestLateAnnouncementReachesTheEdge: UOPAdjustment and BinEpochRefresh carry
// no exp, so a copy delivered 6 minutes or a day late (past TypeData's 5
// minutes) still reaches the Edge's handler. The stamp a late copy carries is
// safe: every epoch write it reaches refuses to move a bound carrier's stamp
// backward (shingo-edge/engine/epoch_monotonic_test.go). Its count is safe
// when fenced, as every count this Core states is (the station rebases it on
// its own stream); an older Core's unfenced copy writes its count as sent.
func TestLateAnnouncementReachesTheEdge(t *testing.T) {
	for _, subject := range []string{SubjectUOPAdjustment, SubjectBinEpochRefresh} {
		if got := DataTTLFor(subject); got != NoExpiry {
			t.Errorf("DataTTLFor(%s) = %v, want NoExpiry", subject, got)
		}
		for _, age := range []time.Duration{6 * time.Minute, 24 * time.Hour} {
			env, err := NewDataEnvelope(subject,
				Address{Role: RoleCore, Station: "core.test"},
				Address{Role: RoleEdge, Station: StationBroadcast},
				map[string]any{"bin_id": 27, "core_node_name": "NODE-A", "epoch": 3})
			if !arrivesLate(t, env, err, age) {
				t.Errorf("%s delivered %v late was dropped at the ingestor; the station keeps "+
					"counting under a generation that has ended", subject, age)
			}
		}
	}
}

// TestLateStagedReachesTheEdge: order.staged is the one message that names the
// wait a robot stands at, and the station offers RELEASE for the wait it
// names, so a copy an outage held 11 minutes or a day still reaches it.
func TestLateStagedReachesTheEdge(t *testing.T) {
	wait := 1
	for _, age := range []time.Duration{11 * time.Minute, 24 * time.Hour} {
		env, err := NewEnvelope(TypeOrderStaged,
			Address{Role: RoleCore, Station: "core.test"},
			Address{Role: RoleEdge, Station: "plant-a.line-1"},
			&OrderStaged{OrderUUID: "leg", StationWait: &wait, WaitKind: WaitKindStation})
		if !arrivesLate(t, env, err, age) {
			t.Errorf("order.staged delivered %v late was dropped at the ingestor; the robot stands at a wait "+
				"its station offers no RELEASE for", age)
		}
	}
}
