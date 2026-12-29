package www

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/logship"
	"shingoedge/store"
	"shingoedge/store/stationlog"
)

// seedOutboxRow enqueues one row and, when exhausted is true, drives it past
// the retry cap so it lands in the dead-letter state.
func seedOutboxRow(t *testing.T, db *store.DB, msgType string, exhausted bool) int64 {
	t.Helper()
	id, err := db.EnqueueOutbox([]byte(`{"x":1}`), msgType)
	testutil.MustNoErr(t, err, "enqueue outbox")
	if exhausted {
		testutil.MustNoErr(t, db.MarkOutboxExhausted(id, "seeded by test"), "mark exhausted")
	}
	return id
}

func getStatus(t *testing.T, h *Handlers, r *chi.Mux) map[string]any {
	t.Helper()
	r.Get("/status", h.apiStatus)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status = %d, want 200 — a 503 means the engine no longer "+
			"satisfies statusEngine, which makes every assertion below vacuous",
			rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /status: %v (body %q)", err, rec.Body.String())
	}
	return body
}

// TestStatus_ReportsDeadLettersAndLastPublish pins that /status reports
// dead_letters beside outbox_depth, exhausted rows outside the depth, and the
// last publish's outcome and time, while kafka_connected keeps its name.
//
// Scar: through an outage at Springfield, /status read healthy while 120
// messages were lost for good: kafka_connected only says a writer exists, so
// it stayed true, and the depth fell back to zero as rows exhausted their
// retries, which looked like recovery.
func TestStatus_ReportsDeadLettersAndLastPublish(t *testing.T) {
	t.Parallel()
	h, r := newTestHandlers(t)
	eng := h.orchestration.(*stubEngine)

	seedOutboxRow(t, eng.db, "test.pending", false)
	seedOutboxRow(t, eng.db, "test.dead", true)
	seedOutboxRow(t, eng.db, "test.dead", true)

	publishedAt := time.Date(2026, 8, 21, 19, 41, 10, 0, time.UTC)
	eng.statusKafkaConnected = true
	eng.statusLastPublishOK = false
	eng.statusLastPublishAt = publishedAt
	eng.statusLastPublishEver = true

	body := getStatus(t, h, r)

	dead, ok := body["dead_letters"]
	if !ok {
		t.Fatal("dead_letters missing — pending depth cannot be read on its own, " +
			"because it falls as rows die and that is indistinguishable from recovery")
	}
	if got := dead.(float64); got != 2 {
		t.Errorf("dead_letters = %v, want 2", got)
	}
	if got := body["outbox_depth"].(float64); got != 1 {
		t.Errorf("outbox_depth = %v, want 1 — exhausted rows must not be counted "+
			"as pending, they will never be sent again", got)
	}

	if _, ok := body["kafka_last_publish_ok"]; !ok {
		t.Fatal("kafka_last_publish_ok missing — it is the only field on this " +
			"endpoint that reports broker reachability")
	}
	if got := body["kafka_last_publish_ok"].(bool); got {
		t.Error("kafka_last_publish_ok = true, want false — the stub's last publish failed")
	}
	at, ok := body["kafka_last_publish_at"].(string)
	if !ok {
		t.Fatal("kafka_last_publish_at missing after a publish attempt")
	}
	if parsed, err := time.Parse(time.RFC3339Nano, at); err != nil {
		t.Errorf("kafka_last_publish_at %q does not parse: %v", at, err)
	} else if !parsed.Equal(publishedAt) {
		t.Errorf("kafka_last_publish_at = %v, want %v", parsed, publishedAt)
	}

	// kafka_connected keeps its name and its value. Renaming a key on an
	// on-call JSON surface breaks whatever is already parsing it; the fix is
	// the new field beside it, not a rename.
	if got, ok := body["kafka_connected"].(bool); !ok || !got {
		t.Errorf("kafka_connected = %v, want true — the existing field must keep "+
			"its meaning and name", body["kafka_connected"])
	}
}

// TestStatus_NoPublishYetOmitsTimestamp pins the freshly booted case: before
// any publish, kafka_last_publish_at is absent and kafka_last_publish_ok false.
func TestStatus_NoPublishYetOmitsTimestamp(t *testing.T) {
	t.Parallel()
	h, r := newTestHandlers(t)

	eng := h.orchestration.(*stubEngine)
	eng.statusLastPublishEver = false

	body := getStatus(t, h, r)

	if _, present := body["kafka_last_publish_at"]; present {
		t.Error("kafka_last_publish_at is present before any publish attempt — it " +
			"must be omitted, or a just-booted Edge reads as having failed")
	}
	if got := body["kafka_last_publish_ok"].(bool); got {
		t.Error("kafka_last_publish_ok = true before any publish attempt")
	}
}

// TestStatus_SaysWhetherCountsReachCore pins /status's station_log, read from
// a real shipper over a one-row log: a Core that answers the heartbeat without
// the log gets the words "counts are not reaching Core"; a Core that names it
// reads as shipping, with its applied row and how far behind. With no shipper
// the key is absent (TestStatus_Keys_FeedsPin).
func TestStatus_SaysWhetherCountsReachCore(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		answer *protocol.LogAnswer
		state  logship.State
		says   string
	}{
		{"an older Core", nil, logship.StateNotNamed, "counts are not reaching Core: "},
		{"a Core naming the log", &protocol.LogAnswer{Capability: protocol.LogCapability, Era: 1, Applied: 1},
			logship.StateShipping, "shipping: Core holds the log through row 1, 0 behind"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h, r := newTestHandlers(t)
			eng := h.orchestration.(*stubEngine)
			_, err := stationlog.Append(eng.db.DB, protocol.LogKindStart, protocol.LogStartBody{Mark: "m", At: "x"})
			testutil.MustNoErr(t, err, "a start row")
			sh := logship.New(eng.db.DB, func([]byte) error { return nil }, "test.station")
			testutil.MustNoErr(t, sh.ShipPending(), "the walk")
			sh.Head()
			sh.TakeAnswer(c.answer)
			st := sh.Status()
			eng.statusStationLog = &st

			got, _ := getStatus(t, h, r)["station_log"].(map[string]any)
			says, _ := got["says"].(string)
			if got["state"] != string(c.state) || !strings.HasPrefix(says, c.says) || got["head"] != float64(1) {
				t.Errorf("/status station_log = %v, want state %s, head 1, words opening %q", got, c.state, c.says)
			}
		})
	}
}
