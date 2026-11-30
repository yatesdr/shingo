package sourceability

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// TTERetention is how long a kept projection is worth keeping.
//
// Long enough to cover several consumption-rate windows plus the slack to
// notice a bad one and re-score against it; short enough that the table stays
// traffic rather than a ledger. Nothing reads a sample older than the window it
// is scoring, so a longer horizon would buy storage and no answer.
const TTERetention = 45 * 24 * time.Hour

// maxSampleParams keeps one INSERT inside Postgres' 65535-parameter ceiling:
// ten placeholders per row, chunked well under it, so no pass loses its samples
// to a driver error.
const sampleChunkRows = 1000

// RecordTTESamples writes one pass's time-to-empty projections and ages out the
// ones past retention: one multi-row INSERT and the prunes per full pass, not
// per claim and not on the debounced path. computed_at is Postgres' now(), so
// a pass's rows share one instant and the sample clock is the server
// demand_origins.opened_at is stamped on: a host clock hours out would turn
// the score's errors into clock skew. Best-effort: the caller logs and
// continues, so a lost history row does not stop the verdicts.
func RecordTTESamples(db *sql.DB, samples []TTESample, retain time.Duration) error {
	if err := insertTTESamples(db, samples); err != nil {
		return err
	}
	return pruneTTESamples(db, retain)
}

func insertTTESamples(db *sql.DB, samples []TTESample) error {
	for start := 0; start < len(samples); start += sampleChunkRows {
		end := min(start+sampleChunkRows, len(samples))
		if err := insertTTEChunk(db, samples[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func insertTTEChunk(db *sql.DB, samples []TTESample) error {
	if len(samples) == 0 {
		return nil
	}
	var (
		rows = make([]string, 0, len(samples))
		args = make([]any, 0, len(samples)*11)
	)
	for _, s := range samples {
		n := len(args)
		rows = append(rows, fmt.Sprintf("(NOW(),$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			n+1, n+2, n+3, n+4, n+5, n+6, n+7, n+8, n+9, n+10, n+11))
		// A projection that is not Known has NO time-to-empty — nothing staged,
		// or no consumption in the rate window. It stores as NULL rather than 0:
		// zero reads as "empty right now", which is the opposite of what an
		// unknown means, and the score counts NULLs as coverage blind spots.
		var tte any
		if s.Line.Known {
			tte = s.Line.TimeToEmpty.Seconds()
		}
		// An unset Kind writes as a cell sample, which is also the column's
		// default — the two agree so a row cannot mean one thing to the writer
		// and another to the reader. It is spelled here rather than left to the
		// default because the INSERT names the column, and a named column with
		// an empty value takes the empty value, not the default.
		kind := s.Kind
		if kind == "" {
			kind = SampleKindCell
		}
		args = append(args,
			s.ProcessID, s.StyleID, s.Line.NodeName, s.Line.PayloadCode,
			s.Line.UOPRemaining, s.Line.RatePerSec, tte,
			string(s.StyleStatus), s.ReorderPoint, s.Line.RateGrain, kind)
	}
	_, err := db.Exec(`INSERT INTO tte_samples
		(computed_at, process_id, style_id, core_node_name, payload_code,
		 uop_remaining, rate_per_sec, tte_seconds, style_status, reorder_point, rate_grain, kind)
		VALUES `+strings.Join(rows, ","), args...)
	if err != nil {
		return fmt.Errorf("sourceability: insert tte samples: %w", err)
	}
	return nil
}

// pruneTTESamples drops samples past retention. Runs in the same pass as the
// insert rather than as its own sweep: the cadence is already right, and a
// separate timer would be a second thing to configure, start and fail silently.
func pruneTTESamples(db *sql.DB, retain time.Duration) error {
	secs := retain.Seconds()
	if secs <= 0 {
		return nil
	}
	if _, err := db.Exec(
		`DELETE FROM tte_samples WHERE computed_at < NOW() - make_interval(secs => $1)`, secs); err != nil {
		return fmt.Errorf("sourceability: prune tte samples: %w", err)
	}
	// The drain ledger rides the same sweep: the rate window is 30 minutes and
	// the retention is forensic slack, as for the samples. One more bounded
	// DELETE per pass, not a second timer.
	if _, err := db.Exec(
		`DELETE FROM lineside_drain_ledger WHERE applied_at < NOW() - make_interval(secs => $1)`, secs); err != nil {
		return fmt.Errorf("sourceability: prune lineside drain ledger: %w", err)
	}
	return nil
}
