package protocol

import (
	"encoding/json"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
)

// captureLog redirects the standard logger for one test.
//
// It restores the previous writer, not nil: log.SetOutput(nil) leaves the
// global logger writing to a nil io.Writer, and the next log call in the
// process segfaults, which is how the plant.claims docker crash was caused.
func captureLog(t *testing.T, w io.Writer) func() {
	t.Helper()
	prev := log.Writer()
	flags := log.Flags()
	log.SetOutput(w)
	log.SetFlags(0)
	return func() {
		log.SetOutput(prev)
		log.SetFlags(flags)
	}
}

// expiredRawEnvelope is a data envelope on subject whose ExpiresAt lapsed age
// ago.
func expiredRawEnvelope(t *testing.T, subject string, age time.Duration) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"bin_id": 27, "delta": -3})
	testutil.MustNoErr(t, err, "marshal body")
	payload, err := json.Marshal(&Data{Subject: subject, Body: body})
	testutil.MustNoErr(t, err, "marshal payload")
	now := time.Now().UTC()
	env := Envelope{
		Version:   Version,
		Type:      TypeData,
		ID:        "test-envelope-id",
		Src:       Address{Role: RoleEdge, Station: "plant-a.line-1"},
		Dst:       Address{Role: RoleCore},
		Timestamp: now.Add(-age),
		ExpiresAt: now.Add(-age), // already lapsed
		Payload:   payload,
	}
	raw, err := json.Marshal(&env)
	testutil.MustNoErr(t, err, "marshal envelope")
	return raw
}

// TestIngestor_ExpiredDropIsCounted pins that an expired envelope never reaches
// Dispatch and adds one to ExpiredDrops, the number /status shows.
//
// Scar: the expiry drop was the larger of the two silent loss channels, one
// log line with an envelope UUID and type=data and no counter. Springfield
// discarded hundreds of envelopes a day this way with no signal while the
// sending Edge recorded each as published.
func TestIngestor_ExpiredDropIsCounted(t *testing.T) {
	before := ExpiredDrops()

	ing := NewIngestor(nil)
	dispatched := false
	ing.Dispatch = func(*Envelope) { dispatched = true }

	ing.HandleRaw(expiredRawEnvelope(t, SubjectPlantClaims, time.Hour))

	if dispatched {
		t.Fatal("an expired envelope reached Dispatch — the header gate must drop it " +
			"before any handler runs")
	}
	if got := ExpiredDrops() - before; got != 1 {
		t.Errorf("ExpiredDrops delta = %d, want 1 — without a counter this loss "+
			"channel is invisible on /status", got)
	}
}

// TestSubjectOf pins the part that makes the log line useful. The subject is
// the only field that says whether a dropped message mattered — a lineside
// snapshot is superseded within 60s, a pile level only by the pile's next
// change — and it is NOT on RawHeader, so it takes a second decode.
func TestSubjectOf(t *testing.T) {
	t.Parallel()

	raw := expiredRawEnvelope(t, SubjectLinesideBucketLevel, time.Minute)
	if got := subjectOf(raw); got != SubjectLinesideBucketLevel {
		t.Errorf("subjectOf = %q, want %q", got, SubjectLinesideBucketLevel)
	}

	// Undecodable and non-data envelopes degrade to "" rather than failing the
	// drop path — the message is being discarded either way, and a panic or an
	// early return here would lose the log line as well as the message.
	if got := subjectOf([]byte("{not json")); got != "" {
		t.Errorf("subjectOf(garbage) = %q, want empty", got)
	}
	if got := subjectOf([]byte(`{"v":1,"type":"order.cancel","p":{"order_id":7}}`)); got != "" {
		t.Errorf("subjectOf(non-data) = %q, want empty", got)
	}
}

// TestIngestor_ExpiredDropLogsSubject pins that the drop's log line names the
// subject and how late the message was: with the UUID and type alone, the
// drops can be counted but not what was lost.
func TestIngestor_ExpiredDropLogsSubject(t *testing.T) {
	var buf strings.Builder
	defer captureLog(t, &buf)()

	ing := NewIngestor(nil)
	ing.HandleRaw(expiredRawEnvelope(t, SubjectLinesideBucketLevel, 90*time.Minute))

	line := buf.String()
	if !strings.Contains(line, "subject="+SubjectLinesideBucketLevel) {
		t.Errorf("drop line does not name the subject: %q", line)
	}
	if !strings.Contains(line, "expired") || !strings.Contains(line, "ago") {
		t.Errorf("drop line does not report how late the message was: %q", line)
	}
}

// TestIngestor_OnExpiredHearsTheLateMessage: an expired envelope still never
// reaches Dispatch, and OnExpired (Core's answer to a late ask) is handed it,
// decoded, after the drop is counted; a filter that refuses the envelope keeps
// it from OnExpired too.
func TestIngestor_OnExpiredHearsTheLateMessage(t *testing.T) {
	ing := NewIngestor(nil)
	dispatched := false
	ing.Dispatch = func(*Envelope) { dispatched = true }
	var heard []*Envelope
	ing.OnExpired = func(env *Envelope) { heard = append(heard, env) }

	ing.HandleRaw(expiredRawEnvelope(t, SubjectEdgeAsk, time.Minute))
	if dispatched {
		t.Fatal("an expired ask reached Dispatch")
	}
	if len(heard) != 1 || heard[0].ID != "test-envelope-id" || heard[0].Src.Station != "plant-a.line-1" {
		t.Fatalf("OnExpired heard %+v, want the one late envelope, decoded", heard)
	}

	refusing := NewIngestor(func(*RawHeader) bool { return false })
	refusing.OnExpired = func(env *Envelope) { heard = append(heard, env) }
	refusing.HandleRaw(expiredRawEnvelope(t, SubjectEdgeAsk, time.Minute))
	if len(heard) != 1 {
		t.Errorf("an envelope the filter refuses reached OnExpired (%d heard)", len(heard))
	}
}
