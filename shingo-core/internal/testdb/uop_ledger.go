package testdb

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/store"
	"shingocore/store/heartbeat"
)

// SeedAudit writes one bin_uop_ledger row directly, in the deleted delta
// applier's shape: an ordinary delta that applied (before != after, reason
// consume_tick).
func SeedAudit(t *testing.T, db *store.DB, binID int64, before, after int, op, payload string, at time.Time) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO bin_uop_ledger
		(bin_id, before_uop, after_uop, op, source, payload_code, actor, metadata, applied_at)
		VALUES ($1,$2,$3,$4,'test',$5,'test','{"reason":"consume_tick"}',$6)`,
		binID, before, after, op, payload, at)
	testutil.MustNoErr(t, err, "seed audit row")
}

// CopyDrawToHistory writes bin_uop_ledger row ledgerID, an applied bin delta,
// into the draws history of Core's copy of its station's log
// (protocol.LogEraDrawsHistory), keyed by ledger id, as Core's deleted delta
// applier copied each delta it applied: the era's rows stand on disk, and the
// readers of strokes still read them (stationlog.DrawsSQL, CartRowsSQL).
// before_log is the station's stream at the copy: true while Core has never
// held a live era for it. A row that is not an applied delta copies nothing.
func CopyDrawToHistory(t *testing.T, ex interface {
	Exec(query string, args ...any) (sql.Result, error)
}, ledgerID int64) {
	t.Helper()
	_, err := ex.Exec(fmt.Sprintf(`INSERT INTO station_log (station_uid, era, id, kind, body, applied_at)
SELECT l.station_uid, %d, l.id, '%s',
       jsonb_strip_nulls(jsonb_build_object('before_log',
         NOT EXISTS (SELECT 1 FROM station_log_applied e WHERE e.station_uid = l.station_uid AND e.era > 0),
         'verdict', 'stands', 'cart', l.bin_id, 'node_id', l.node_id, 'part', l.payload_code,
         'reason', COALESCE(NULLIF(l.reason, ''), l.metadata->>'reason', ''),
         'before', l.before_uop, 'after', l.after_uop)),
       l.applied_at
  FROM bin_uop_ledger l
 WHERE l.id = $1 AND l.op = 'bin_uop_delta' AND l.station_uid <> ''
ON CONFLICT (station_uid, era, id) DO NOTHING`, protocol.LogEraDrawsHistory, protocol.LogKindDraw), ledgerID)
	testutil.MustNoErr(t, err, fmt.Sprintf("copy ledger row %d into the draws history", ledgerID))
}

// SeedReadingsHistory writes evs into the readings history of Core's copy of
// each one's station's log (protocol.LogEraReadingsHistory), keyed by snapshot
// id, as Core's deleted tick handler copied each tick of a station on the old
// stream: the era's rows stand on disk, and the cells pages read them
// (heartbeat.ListEvents). A snapshot id written again keeps its latest
// reading.
func SeedReadingsHistory(t *testing.T, ex interface {
	Exec(query string, args ...any) (sql.Result, error)
}, evs []heartbeat.PartEvent) {
	t.Helper()
	for _, e := range evs {
		_, err := ex.Exec(fmt.Sprintf(`INSERT INTO station_log (station_uid, era, id, kind, body, applied_at)
VALUES ($1, %d, $2, '%s', jsonb_strip_nulls(jsonb_build_object('process', $3::bigint, 'style', $4::bigint,
         'value', $5::bigint, 'delta', $6::bigint, 'anomaly', NULLIF($7::text, ''),
         'at', to_char($8::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US') || '000Z')), $8)
ON CONFLICT (station_uid, era, id) DO UPDATE SET body = EXCLUDED.body, applied_at = EXCLUDED.applied_at
 WHERE station_log.applied_at < EXCLUDED.applied_at`, protocol.LogEraReadingsHistory, protocol.LogKindReading),
			e.StationUID, e.EdgeSnapshotID, e.ProcessID, e.StyleID, e.CountValue, e.Delta, e.Anomaly, e.RecordedAt)
		testutil.MustNoErr(t, err, fmt.Sprintf("seed %s's reading %d", e.StationUID, e.EdgeSnapshotID))
	}
}
