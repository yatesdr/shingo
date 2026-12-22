package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"shingo/protocol"
)

// demand_origins.go: the Edge's open demand episodes (demand_origins_open).
// A row is one open episode, keyed on episode_key, deleted on close; the
// history is Core's demand_origins, and a second copy here would drift. The
// engine writes through here when an episode opens, is joined, is marked or
// closes, so an episode outlives an Edge restart instead of being minted again
// with the first never closed.
// PIN: TestDemandOrigin_SurvivesRestart

// OpenOrigin is one open demand episode, the whole row: Core is sent state, not
// events, so the close message carries kind, direction, expected orders and the
// rest, which nothing else holds at close time.
type OpenOrigin struct {
	EpisodeKey string
	OriginID   string
	// Revision is monotonic per episode and is what Core's upsert compares.
	// RevisionUnsent marks a row whose open the outbox refused.
	Revision int64

	Kind string
	// Direction holds the cell's role, produce or consume, in the column named
	// direction; empty for the kinds with no cell behind them (threshold,
	// changeover).
	Direction   protocol.ClaimRole
	TriggerKind string
	TriggerRef  string
	// ProcessID is the process name, not processes.id: what the episode key
	// carries and Core's demand_origins.process_id stores, the same value as
	// PlantClaimsReport.ProcessID, so demand joins the plant-claims mirror.
	// Resolved once, at the mint (Engine.processName).
	ProcessID    string
	CoreNodeName string
	PayloadCode  string

	OpenedTotal int
	// ReorderPoint is the claim's reorder level the decision was made at
	// (NodeClaim.DemandLevel): the Edge's auto-reorder, not Core's threshold.
	ReorderPoint int
	// ExpectedOrders is nil when the denominator is UNKNOWABLE — a different
	// state from 1, and one the surface renders as "—" rather than as a ratio
	// somebody would draw a conclusion from.
	ExpectedOrders        *int
	ExpectedUnknownReason string
	RerequestCount        int
	Discretionary         bool
	OpenedAt              time.Time
}

// ErrOriginNotOpen is returned when no episode is open for a key.
var ErrOriginNotOpen = errors.New("no open demand origin for that episode key")

// RevisionUnsent is the revision of an open row Core has heard nothing about: its
// revision 1 never reached the outbox, so no message stands behind the number and
// taking it back breaks nothing Core compares. The sweep reads it off the rows it
// already lists, so the mark costs a statement only when an enqueue failed.
const RevisionUnsent = 0

const openOriginCols = `episode_key, origin_id, revision, kind, direction, trigger_kind,
	trigger_ref, process_id, core_node_name, payload_code, opened_total, reorder_point,
	expected_orders, expected_unknown_reason, rerequest_count, discretionary, opened_at`

func scanOpenOrigin(sc interface{ Scan(...any) error }) (*OpenOrigin, error) {
	var (
		o        OpenOrigin
		expected sql.NullInt64
		opened   string
		disc     int
	)
	if err := sc.Scan(&o.EpisodeKey, &o.OriginID, &o.Revision, &o.Kind, &o.Direction,
		&o.TriggerKind, &o.TriggerRef, &o.ProcessID, &o.CoreNodeName, &o.PayloadCode,
		&o.OpenedTotal, &o.ReorderPoint, &expected, &o.ExpectedUnknownReason,
		&o.RerequestCount, &disc, &opened); err != nil {
		return nil, err
	}
	if expected.Valid {
		v := int(expected.Int64)
		o.ExpectedOrders = &v
	}
	o.Discretionary = disc != 0
	if t, err := time.Parse(time.RFC3339Nano, opened); err == nil {
		o.OpenedAt = t
	}
	return &o, nil
}

// OpenDemandOrigin records a newly minted episode at revision 1. A plain
// INSERT on the episode_key primary key, not an upsert: a conflict means two
// mint sites raced for one place, and it is returned rather than resolved into
// whichever wrote last, since one open episode per place is what the surface
// rests on.
func (db *DB) OpenDemandOrigin(o *OpenOrigin) error {
	var expected any
	if o.ExpectedOrders != nil {
		expected = *o.ExpectedOrders
	}
	disc := 0
	if o.Discretionary {
		disc = 1
	}
	_, err := db.Exec(
		`INSERT INTO demand_origins_open (`+openOriginCols+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.EpisodeKey, o.OriginID, 1, o.Kind, o.Direction, o.TriggerKind,
		o.TriggerRef, o.ProcessID, o.CoreNodeName, o.PayloadCode,
		o.OpenedTotal, o.ReorderPoint, expected, o.ExpectedUnknownReason,
		o.RerequestCount, disc, o.OpenedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("open demand origin %q: %w", o.EpisodeKey, err)
	}
	o.Revision = 1
	return nil
}

// GetOpenDemandOrigin returns the episode open for a key, or ErrOriginNotOpen.
func (db *DB) GetOpenDemandOrigin(episodeKey string) (*OpenOrigin, error) {
	o, err := scanOpenOrigin(db.QueryRow(
		`SELECT `+openOriginCols+` FROM demand_origins_open WHERE episode_key = ?`, episodeKey))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOriginNotOpen
	}
	if err != nil {
		return nil, fmt.Errorf("get open demand origin %q: %w", episodeKey, err)
	}
	return o, nil
}

// ListSkippedWithOpenDemand is the skipped orders whose demand episode is still
// open, that were given no second order and that nothing followed at their
// position: the ones a stop may have left without their follow-on
// (engine recoverSequentialBackfills, once per start).
func (db *DB) ListSkippedWithOpenDemand() ([]int64, error) {
	rows, err := db.Query(`SELECT o.id FROM orders o
		WHERE o.status = ? AND o.sibling_order_id IS NULL
		  AND o.origin_id IN (SELECT origin_id FROM demand_origins_open)
		  AND o.id = (SELECT MAX(n.id) FROM orders n WHERE n.process_node_id = o.process_node_id)
		ORDER BY o.id`, protocol.StatusSkipped)
	if err != nil {
		return nil, fmt.Errorf("list the skipped orders of open demand: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// MarkDemandOriginUnsent takes a row whose revision 1 was refused back to
// RevisionUnsent. A row already past 1 has a later message to carry it.
func (db *DB) MarkDemandOriginUnsent(episodeKey string) error {
	if _, err := db.Exec(`UPDATE demand_origins_open SET revision = ? WHERE episode_key = ? AND revision = 1`,
		RevisionUnsent, episodeKey); err != nil {
		return fmt.Errorf("mark demand origin %q unsent: %w", episodeKey, err)
	}
	return nil
}

// MarkDemandOriginSent moves a RevisionUnsent row to revision 1, reporting whether
// one was there; the sweep sends the open when it was (resendUnsentOpen).
func (db *DB) MarkDemandOriginSent(episodeKey string) (bool, error) {
	res, err := db.Exec(`UPDATE demand_origins_open SET revision = 1 WHERE episode_key = ? AND revision = ?`,
		episodeKey, RevisionUnsent)
	if err != nil {
		return false, fmt.Errorf("mark demand origin %q sent: %w", episodeKey, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark demand origin %q sent: %w", episodeKey, err)
	}
	return n > 0, nil
}

// JoinDemandOrigin records an operator push that joined an already-open
// episode, bumping the revision, and returns the updated row.
//
// The push is NOT a new demand — it is the same one expressed impatiently, and
// "this demand was manually re-requested 6 times" is a better signal than six
// demands of one order each. The revision bump is what makes the re-sent state
// win at Core.
func (db *DB) JoinDemandOrigin(episodeKey string) (*OpenOrigin, error) {
	res, err := db.Exec(
		`UPDATE demand_origins_open
		    SET rerequest_count = rerequest_count + 1, revision = revision + 1
		  WHERE episode_key = ?`, episodeKey)
	if err != nil {
		return nil, fmt.Errorf("join demand origin %q: %w", episodeKey, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrOriginNotOpen
	}
	return db.GetOpenDemandOrigin(episodeKey)
}

// CloseDemandOrigin bumps the revision and returns the full row, so the caller
// can send the closing state. It does not delete the row: the caller enqueues
// the close, then calls DeleteDemandOrigin. ErrOriginNotOpen when nothing is
// open, which callers read as already closed: a close can be reached twice.
// PIN: TestCloseCellEpisode_IsIdempotent
// PIN: TestOriginState_CloseIsEnqueuedBeforeTheRowGoes
func (db *DB) CloseDemandOrigin(episodeKey string) (*OpenOrigin, error) {
	if _, err := db.Exec(
		`UPDATE demand_origins_open SET revision = revision + 1 WHERE episode_key = ?`,
		episodeKey); err != nil {
		return nil, fmt.Errorf("bump revision on close %q: %w", episodeKey, err)
	}
	open, err := db.GetOpenDemandOrigin(episodeKey)
	if err != nil {
		return nil, err
	}
	return open, nil
}

// DeleteDemandOrigin removes a closed episode. Called AFTER its closing state
// has been enqueued: the durable outbox owns delivery from that point, which is
// what lets this table stay "open episodes" rather than becoming "episodes we
// are still responsible for".
func (db *DB) DeleteDemandOrigin(episodeKey string) error {
	if _, err := db.Exec(`DELETE FROM demand_origins_open WHERE episode_key = ?`, episodeKey); err != nil {
		return fmt.Errorf("delete demand origin %q: %w", episodeKey, err)
	}
	return nil
}

// ListOpenDemandOrigins returns every open episode — the input to Edge's
// reconciling sweep, which closes any whose precondition no longer holds
// regardless of whether a notification path fired.
func (db *DB) ListOpenDemandOrigins() ([]OpenOrigin, error) {
	rows, err := db.Query(`SELECT ` + openOriginCols + ` FROM demand_origins_open`)
	if err != nil {
		return nil, fmt.Errorf("list open demand origins: %w", err)
	}
	defer rows.Close()

	var out []OpenOrigin
	for rows.Next() {
		o, err := scanOpenOrigin(rows)
		if err != nil {
			return nil, fmt.Errorf("scan open demand origin: %w", err)
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// ListOpenDemandOriginsForProcess returns the episodes open for one process
// name, every kind (a changeover episode carries the name in the same column).
// It is the read half of a process delete and a node retire, which close each
// episode through the ordinary close writer (Engine.closeProcessEpisodes,
// Engine.closeNodeEpisodes) so Core hears of it; processes.Delete's DELETE,
// keyed the same way, is the backstop. Scoped in SQL: one statement.
// PIN: TestDeleteProcess_ClosesEveryOpenEpisode
func (db *DB) ListOpenDemandOriginsForProcess(processName string) ([]OpenOrigin, error) {
	rows, err := db.Query(`SELECT `+openOriginCols+` FROM demand_origins_open WHERE process_id = ?`, processName)
	if err != nil {
		return nil, fmt.Errorf("list open demand origins for process %q: %w", processName, err)
	}
	defer rows.Close()

	var out []OpenOrigin
	for rows.Next() {
		o, err := scanOpenOrigin(rows)
		if err != nil {
			return nil, fmt.Errorf("scan open demand origin for process %q: %w", processName, err)
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// CellLevelStillBreached reports whether a cell episode's precondition still
// holds: does any live claim of the process's active style, for this payload
// and role, still carry its falling edge (below_reorder_since)? The persisted
// edge answers the level question without recomputing a level. Any claim, not
// the minting one: an A/B pair is two claims, and the process needs the payload
// while either half is below. Only the active style counts: an inactive
// style's flag is frozen at the swap and would hold the episode open. The
// process is joined by name (UNIQUE), the key the episode row carries.
// PIN: TestReconciler_KeepsEpisodeOpenWhileAnyClaimBelow
// PIN: TestReconciler_ClosesEpisodeWhenClaimGone
func (db *DB) CellLevelStillBreached(processName, payloadCode, role string) (bool, error) {
	var n int
	if err := db.QueryRow(`
		SELECT COUNT(*)
		  FROM style_node_claims c
		  JOIN processes p ON p.active_style_id = c.style_id
		 WHERE p.name = ? AND c.payload_code = ? AND c.role = ?
		   AND c.retired_at IS NULL
		   AND c.below_reorder_since IS NOT NULL
		   AND c.below_reorder_since != ''`,
		processName, payloadCode, role).Scan(&n); err != nil {
		return false, fmt.Errorf("cell level still breached process=%q payload=%q role=%q: %w",
			processName, payloadCode, role, err)
	}
	return n > 0, nil
}

// CellPayloadStillClaimed reports whether the active style still claims this
// payload at this process in this direction, regardless of level.
//
// It is what separates the two ways a cell precondition stops holding. The
// level flag being clear says only that nothing is below; it does not say
// whether that is because material arrived or because the claim stopped
// existing. Those are a healthy ending and a silent disappearance, and a
// close_reason that merged them would make the second invisible — which is
// precisely the failure the reconciler is here to catch.
func (db *DB) CellPayloadStillClaimed(processName, payloadCode, role string) (bool, error) {
	var n int
	if err := db.QueryRow(`
		SELECT COUNT(*)
		  FROM style_node_claims c
		  JOIN processes p ON p.active_style_id = c.style_id
		 WHERE p.name = ? AND c.payload_code = ? AND c.role = ?
		   AND c.retired_at IS NULL`,
		processName, payloadCode, role).Scan(&n); err != nil {
		return false, fmt.Errorf("cell payload still claimed process=%q payload=%q role=%q: %w",
			processName, payloadCode, role, err)
	}
	return n > 0, nil
}

// SetClaimBelowReorderSince stamps or clears (nil) a claim's falling edge. The
// engine calls it on a crossing, not on every PLC consume tick, so the stamp
// does not move while the level stays below.
// PIN: TestEvaluateCellLevel_FallingEdgeStampsOnce
func (db *DB) SetClaimBelowReorderSince(claimID int64, since *time.Time) error {
	var v any
	if since != nil {
		v = since.UTC().Format(time.RFC3339Nano)
	}
	if _, err := db.Exec(
		`UPDATE style_node_claims SET below_reorder_since = ? WHERE id = ?`, v, claimID); err != nil {
		return fmt.Errorf("set below_reorder_since claim=%d: %w", claimID, err)
	}
	return nil
}

// GetClaimBelowReorderSince reads a claim's falling edge, nil when not below.
func (db *DB) GetClaimBelowReorderSince(claimID int64) (*time.Time, error) {
	var since sql.NullString
	if err := db.QueryRow(
		`SELECT below_reorder_since FROM style_node_claims WHERE id = ?`, claimID).Scan(&since); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get below_reorder_since claim=%d: %w", claimID, err)
	}
	if !since.Valid || since.String == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, since.String)
	if err != nil {
		return nil, nil
	}
	return &t, nil
}
