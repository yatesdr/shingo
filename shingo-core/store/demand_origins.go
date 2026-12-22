package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/internal/helpers"
	"shingocore/store/nodes"
)

// ErrEpisodeAlreadyOpen is what OpenCoreEpisode wraps when the partial unique
// index refused the mint: another writer already holds this episode key open.
// It is a distinct error rather than a swallowed one so a caller can decide
// what a lost race means to it — the threshold monitor re-reads the open row
// and joins it — while any other failure stays a failure.
var ErrEpisodeAlreadyOpen = errors.New("an episode is already open for this key")

// openKeyIndex is the partial unique index behind "one open episode per key"
// (migration v59). Matched by name so an unrelated unique violation on this
// table is never mistaken for a lost mint race.
const openKeyIndex = "idx_demand_origins_open_key"

func isOpenKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == openKeyIndex
}

// demand_origins.go is Core's history of every demand episode: a continuous
// period during which a specific place needed material. Edge keeps only what is
// open (demand_origins_open) and deletes the row on close; this table keeps every
// episode. Edge sends the whole episode row on every change, stamped with a
// monotonic revision, and Core upserts it under a revision guard rather than
// replaying events into a second copy. So a duplicate is a no-op, an
// out-of-order pair resolves by comparison, a lost message heals on the next
// change, and the close alone converges.
// PIN: TestUpsertDemandOrigin_RevisionGuard
// PIN: TestUpsertDemandOrigin_CloseAloneConverges

// DemandOrigin is one episode as Core stores it. The type lives in domain/ and
// this is an alias: www handlers may not import shingocore/store (depguard), so
// a row shape a handler names is declared where a handler can reach it, as
// sourceability_event.go does.
type DemandOrigin = domain.DemandOrigin

// DemandEpisode is an episode plus its child-order count. Also domain-owned;
// see the note above.
type DemandEpisode = domain.DemandEpisode

// Close reasons Core assigns on its own. Edge's live in protocol.
const (
	// CloseReasonSuperseded is domain-owned for the same reason as the type.
	// The reasoning behind the value lives with it.
	CloseReasonSuperseded = domain.CloseReasonSuperseded
)

// UpsertDemandOrigin applies one state message under the revision guard, which
// is per origin_id: two episodes for one place have no ordering, hence
// SupersedeOpenEpisode. On update it touches only what Edge authors: signal_count
// is Core's own tally, and setting it would zero it on every Edge message
// (TestUpsertDemandOrigin_DoesNotZeroCoreOwnedFields). A blank payload or node
// keeps what an earlier revision said: an older Edge's changeover episode carries
// neither, and no Edge sends a later revision to say a named one is gone.
// PIN: TestKanbanPin_TheUpsertKeepsPayloadAndNodeABlankRevisionOmits
func (db *DB) UpsertDemandOrigin(o DemandOrigin) error {
	var expected any
	if o.ExpectedOrders != nil {
		expected = *o.ExpectedOrders
	}
	_, err := db.Exec(`
		INSERT INTO demand_origins (
		    origin_id, revision, episode_key, kind, direction, trigger_kind,
		    trigger_ref, station_uid, process_id, core_node_name, payload_code,
		    opened_at, opened_total, threshold, expected_orders,
		    expected_reason, rerequest_count, discretionary, closed_at, close_reason,
		    closed_by
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
		ON CONFLICT (origin_id) DO UPDATE SET
		    revision         = EXCLUDED.revision,
		    episode_key      = EXCLUDED.episode_key,
		    kind             = EXCLUDED.kind,
		    direction        = EXCLUDED.direction,
		    trigger_kind     = EXCLUDED.trigger_kind,
		    trigger_ref      = EXCLUDED.trigger_ref,
		    station_uid       = EXCLUDED.station_uid,
		    process_id       = EXCLUDED.process_id,
		    core_node_name   = COALESCE(NULLIF(EXCLUDED.core_node_name, ''), demand_origins.core_node_name),
		    payload_code     = COALESCE(NULLIF(EXCLUDED.payload_code, ''), demand_origins.payload_code),
		    opened_at        = EXCLUDED.opened_at,
		    opened_total     = EXCLUDED.opened_total,
		    threshold        = EXCLUDED.threshold,
		    expected_orders  = EXCLUDED.expected_orders,
		    expected_reason  = EXCLUDED.expected_reason,
		    rerequest_count  = EXCLUDED.rerequest_count,
		    discretionary    = EXCLUDED.discretionary,
		    closed_at        = EXCLUDED.closed_at,
		    close_reason     = EXCLUDED.close_reason,
		    closed_by        = EXCLUDED.closed_by
		WHERE demand_origins.revision < EXCLUDED.revision`,
		o.OriginID, o.Revision, o.EpisodeKey, o.Kind, o.Direction, o.Trigger,
		o.TriggerRef, o.StationUID, o.ProcessID, o.CoreNodeName, o.PayloadCode,
		o.OpenedAt, o.OpenedTotal, o.Threshold, expected,
		o.ExpectedUnknownReason, o.RerequestCount, o.Discretionary,
		o.ClosedAt, o.CloseReason, nullIfEmpty(o.ClosedBy))
	if err != nil {
		return fmt.Errorf("upsert demand origin %s: %w", o.OriginID, err)
	}
	return nil
}

// SupersedeOpenEpisode closes any episode opened before this one still holding
// this place open: the outbox drainer does not stop at a failed message, so B's
// open can arrive at a key A's unpublished close still holds. Edge cannot mint B
// while A is open (episode_key is demand_origins_open's primary key), so B
// proves A ended, and nothing about an episode opened after it (A's open read
// again must not close B). The revision stays, so A's real close still wins. A
// forecast at the key is promoted, not superseded: re-keyed to the Edge's
// origin_id at revision 0, so the Edge's first message (revision 1) lands on it
// with signal_count kept; not when that origin_id already names a row. Returns
// the superseded count only.
// PIN: TestSupersedeOpenEpisode_YieldsToTheRealClose
// PIN: TestEdgeOpen_PromotesTheForecastNotSupersedes, TestEdgeOpen_ALateOpenClosesNothingNewer
func (db *DB) SupersedeOpenEpisode(episodeKey, newOriginID string, at time.Time) (int64, error) {
	var n int64
	err := db.QueryRow(`
		WITH promoted AS (
		    UPDATE demand_origins
		       SET origin_id = $4, revision = 0
		     WHERE episode_key = $3
		       AND `+helpers.DemandForecastSQL("")+`
		       AND NOT EXISTS (SELECT 1 FROM demand_origins x WHERE x.origin_id = $4)
		    RETURNING 1
		), superseded AS (
		    UPDATE demand_origins
		       SET closed_at = $1, close_reason = $2
		     WHERE episode_key = $3
		       AND origin_id <> $4
		       AND opened_at < $1
		       AND `+helpers.DemandOpenSQL("")+`
		    RETURNING 1
		)
		SELECT COUNT(*) FROM superseded`,
		at, CloseReasonSuperseded, episodeKey, newOriginID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("supersede open episode %q: %w", episodeKey, err)
	}
	return n, nil
}

// OpenThresholdEpisode mints a Core-owned threshold episode at revision 1. If
// something already holds this place open the write fails (ErrEpisodeAlreadyOpen)
// rather than creating a second demand for one need; a forecast at the place is
// promoted (OpenCoreEpisode). Core mints this kind and the kanban keeper's; cell
// and changeover episodes are authored on Edge. It is one line over
// OpenCoreEpisode, kept as a name for the threshold monitor and its tests.
func (db *DB) OpenThresholdEpisode(o DemandOrigin) (string, error) {
	return db.OpenCoreEpisode(o)
}

// OpenCoreEpisode mints a Core-owned episode of the row's kind at revision 1.
// The duplicate guard is the database: the partial unique index on episode_key
// (one unsettled record per place) lets two racing ticks need no lock, and the
// loser gets ErrEpisodeAlreadyOpen with nothing stamped, so its next tick
// retries. A forecast at the key is promoted: the conflict arm stamps the
// opening onto it and keeps its origin_id. The caller stamps its order or ask
// with the id returned, the forecast's when one was promoted and o.OriginID
// otherwise. One statement either way.
// PIN: TestOpenCoreEpisode_PromotesTheForecastAtItsKey
func (db *DB) OpenCoreEpisode(o DemandOrigin) (string, error) {
	var expected any
	if o.ExpectedOrders != nil {
		expected = *o.ExpectedOrders
	}
	var id string
	err := db.QueryRow(`
		INSERT INTO demand_origins (
		    origin_id, revision, episode_key, kind, trigger_ref, station_uid,
		    core_node_name, payload_code, opened_at, opened_total, threshold,
		    expected_orders, expected_reason, signal_count
		) VALUES ($1,1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,0)
		ON CONFLICT (episode_key) WHERE `+helpers.DemandUnsettledSQL("")+` DO UPDATE SET
		    opened_at       = EXCLUDED.opened_at,
		    opened_total    = EXCLUDED.opened_total,
		    threshold       = EXCLUDED.threshold,
		    station_uid      = EXCLUDED.station_uid,
		    trigger_ref     = EXCLUDED.trigger_ref,
		    core_node_name  = EXCLUDED.core_node_name,
		    payload_code    = EXCLUDED.payload_code,
		    expected_orders = EXCLUDED.expected_orders,
		    expected_reason = EXCLUDED.expected_reason
		  WHERE `+helpers.DemandForecastSQL("demand_origins")+`
		RETURNING origin_id`,
		o.OriginID, o.EpisodeKey, o.Kind, o.TriggerRef, o.StationUID,
		o.CoreNodeName, o.PayloadCode, o.OpenedAt, o.OpenedTotal, o.Threshold,
		expected, o.ExpectedUnknownReason).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("open core episode %s (%s): %w", o.OriginID, o.EpisodeKey, ErrEpisodeAlreadyOpen)
	}
	if isOpenKeyViolation(err) {
		return "", fmt.Errorf("open core episode %s (%s): %w: %w", o.OriginID, o.EpisodeKey, ErrEpisodeAlreadyOpen, err)
	}
	if err != nil {
		return "", fmt.Errorf("open core episode %s (%s): %w", o.OriginID, o.EpisodeKey, err)
	}
	return id, nil
}

// OpenOriginForKey returns the origin id of the open episode for one episode
// key, or "" when none is open. At most one row, and an index probe: the
// partial unique index on (episode_key) WHERE closed_at IS NULL is both the
// guarantee and the access path.
//
// It answers three questions in one read — is an episode open here, which
// one, and what does a fire stamp — which is why the threshold monitor reads
// it per place per evaluation rather than keeping a copy.
func (db *DB) OpenOriginForKey(episodeKey string) (string, error) {
	var id string
	err := db.QueryRow(`SELECT origin_id FROM demand_origins
		WHERE episode_key = $1 AND `+helpers.DemandOpenSQL(""), episodeKey).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read open episode %s: %w", episodeKey, err)
	}
	return id, nil
}

// CloseDemandOriginByID ends an episode Core owns (threshold or kanban). It
// leaves the revision alone, as CloseDemandOriginInferred does with the same
// UPDATE; the two differ only in whose episode the caller says it is closing.
// Closing an already-closed episode is a no-op, since several sites and the
// sweep may race to close one. Returns whether a row moved, so a caller reports
// work done rather than attempted.
func (db *DB) CloseDemandOriginByID(originID, reason, closedBy string, at time.Time) (bool, error) {
	res, err := db.Exec(`
		UPDATE demand_origins
		   SET closed_at = $1, close_reason = $2, closed_by = $3
		 WHERE origin_id = $4 AND `+helpers.DemandUnsettledSQL(""),
		at, reason, nullIfEmpty(closedBy), originID)
	if err != nil {
		return false, fmt.Errorf("close demand origin %s: %w", originID, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// CloseDemandOriginInferred ends an episode Core did not author, without
// touching the revision, as SupersedeOpenEpisode does: the Edge's true close is
// still in flight or awaiting retry at the revision Edge stamped, and a bump
// would make the upsert guard discard it when it lands. So this close is a
// placeholder: it stops an ended demand rendering as a permanent alarm and
// steps aside when the owner says what happened.
// PIN: TestSupersedeOpenEpisode_YieldsToTheRealClose
func (db *DB) CloseDemandOriginInferred(originID, reason, closedBy string, at time.Time) (bool, error) {
	res, err := db.Exec(`
		UPDATE demand_origins
		   SET closed_at = $1, close_reason = $2, closed_by = $3
		 WHERE origin_id = $4 AND `+helpers.DemandUnsettledSQL(""),
		at, reason, nullIfEmpty(closedBy), originID)
	if err != nil {
		return false, fmt.Errorf("close demand origin (inferred) %s: %w", originID, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// OpenEpisodeState is one open episode as the reconciling sweep sees it: the
// identity, plus the two facts the sweep decides on that are NOT on the row.
//
// Children and the last-contact timestamp are computed in the same query as the
// episode because fetching them one round trip at a time would be N+1 over a
// set whose whole cost argument is that it is small.
type OpenEpisodeState struct {
	OriginID   string
	EpisodeKey string
	Kind       string
	StationUID string
	OpenedAt   time.Time

	// Children is COUNT(orders WHERE origin_id = this). Zero is the input to
	// the childless auto-close.
	Children int

	// EdgeLastSeen is when Core last heard from this station
	// (edge_registry.last_heartbeat), nil when it cannot say: no registry row,
	// or a registration with no heartbeat since. It is the timestamp, not
	// edge_registry.status, which stays 'active' unless another loop marks it
	// stale; an absent answer is an unknown, which decorates and does not close
	// (engine's classifyEdgeContact decides).
	EdgeLastSeen *time.Time
}

// ListOpenEpisodeStates returns every open episode with its child count and the
// time Core last heard from the Edge that owns it.
//
// COST IS BOUNDED BY OPEN-EPISODE COUNT, which is one per place currently short
// of material. That is what makes a per-episode subquery affordable here where
// it would be indefensible on a tick path — and idx_orders_origin_id is a
// partial index on exactly this lookup.
func (db *DB) ListOpenEpisodeStates() ([]OpenEpisodeState, error) {
	rows, err := db.Query(`
		SELECT o.origin_id, o.episode_key, o.kind, o.station_uid, o.opened_at,
		       (SELECT COUNT(*) FROM orders c WHERE c.origin_id = o.origin_id),
		       e.last_heartbeat
		  FROM demand_origins o
		  LEFT JOIN edge_registry e ON e.station_uid = o.station_uid
		 WHERE ` + helpers.DemandOpenSQL("o") + `
		 ORDER BY o.opened_at`)
	if err != nil {
		return nil, fmt.Errorf("list open episode states: %w", err)
	}
	defer rows.Close()

	var out []OpenEpisodeState
	for rows.Next() {
		var s OpenEpisodeState
		if err := rows.Scan(&s.OriginID, &s.EpisodeKey, &s.Kind, &s.StationUID,
			&s.OpenedAt, &s.Children, &s.EdgeLastSeen); err != nil {
			return nil, fmt.Errorf("scan open episode state: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// AgeOutOrphanOrders retires orphan findings older than the cutoff.
//
// It stamps orphan_aged_at and leaves origin_class alone: that is a create-time
// fact, and what changes is only whether the order is still asked about. The
// `orphan_aged_at IS NULL` guard keeps the sweep from restamping, so the stamp
// measures the order, not the sweep. The column serves the fresh/aged split;
// the orphan trend keys on orders.created_at (domain.OrphanBucket). Returns the
// number retired, so the sweep is auditable.
func (db *DB) AgeOutOrphanOrders(createdBefore, agedAt time.Time) (int64, error) {
	res, err := db.Exec(`
		UPDATE orders
		   SET orphan_aged_at = $1
		 WHERE origin_class = $2
		   AND orphan_aged_at IS NULL
		   AND created_at < $3`,
		agedAt, protocol.OriginClassOrphan, createdBefore)
	if err != nil {
		return 0, fmt.Errorf("age out orphan orders: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// OrphanFinding is one order that should have carried an origin and didn't.
type OrphanFinding struct {
	EdgeUUID  string
	Requester string
	CreatedAt time.Time

	// AgedAt is when the sweep stopped asking about this one. NIL MEANS IT IS
	// STILL A LIVE FINDING — the whole aged/fresh split is this one predicate,
	// and it is derived here rather than stored as a class because the class
	// answers a different question that was already answered at create time.
	AgedAt *time.Time
}

// ListOrphanFindings returns the orphan bucket, live findings first: the reader
// orphan_aged_at needs, since a column is not done until something reads it
// back. It is unbounded on purpose: the bucket (orders whose origin went
// missing) should be near-empty, and if it is large that is the finding.
func (db *DB) ListOrphanFindings() ([]OrphanFinding, error) {
	rows, err := db.Query(`
		SELECT edge_uuid, `+helpers.RequesterSQL("")+`, created_at, orphan_aged_at
		  FROM orders
		 WHERE origin_class = $1
		 ORDER BY orphan_aged_at NULLS FIRST, created_at`, protocol.OriginClassOrphan)
	if err != nil {
		return nil, fmt.Errorf("list orphan findings: %w", err)
	}
	defer rows.Close()

	var out []OrphanFinding
	for rows.Next() {
		var f OrphanFinding
		if err := rows.Scan(&f.EdgeUUID, &f.Requester, &f.CreatedAt, &f.AgedAt); err != nil {
			return nil, fmt.Errorf("scan orphan finding: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListOpenEpisodesOfKind returns every open episode of one kind, one query for
// both kinds Core mints. The threshold monitor's startupSweep rehydrates from
// it, so a restart does not mint a duplicate for every place below threshold;
// the kanban keeper holds no episode state in memory, so this read is its
// memory and a restart is an ordinary tick.
// PIN: TestListOpenEpisodesOfKind_SeparatesKinds
func (db *DB) ListOpenEpisodesOfKind(kind string) ([]DemandOrigin, error) {
	rows, err := db.Query(`
		SELECT origin_id, revision, episode_key, station_uid, core_node_name,
		       payload_code, opened_at, opened_total, threshold
		  FROM demand_origins
		 WHERE kind = $1 AND `+helpers.DemandOpenSQL(""), kind)
	if err != nil {
		return nil, fmt.Errorf("list open %s episodes: %w", kind, err)
	}
	defer rows.Close()

	var out []DemandOrigin
	for rows.Next() {
		var o DemandOrigin
		if err := rows.Scan(&o.OriginID, &o.Revision, &o.EpisodeKey, &o.StationUID,
			&o.CoreNodeName, &o.PayloadCode, &o.OpenedAt, &o.OpenedTotal, &o.Threshold); err != nil {
			return nil, fmt.Errorf("scan open %s episode: %w", kind, err)
		}
		o.Kind = kind
		out = append(out, o)
	}
	return out, rows.Err()
}

// KeeperEpisode is an open kanban episode with what the keeper asks of its live
// orders: its asks (CountLiveRootsByOrigin's count) and the oldest parked one's
// queue cause, sentence and birth (OldestAt nil: nothing is parked).
type KeeperEpisode struct {
	DemandOrigin
	Asked        int
	OldestCause  string
	OldestReason string
	OldestAt     *time.Time
}

// ListOpenKeeperEpisodes reads every open kanban episode with its live orders,
// in one statement: the keeper's memory, its asked count and its parked-ness
// together. Asked counts live root orders, for the reason on
// CountLiveRootsByOrigin: a dig's legs are not more demand. Parked reads every live
// order of the episode with a queue cause, the longest-waiting first (by created_at
// then id, as ListOrdersByOrigin reads them).
// PIN: TestKanbanCounts_TheBatchedReadsAgreeWithTheSingleReads
func (db *DB) ListOpenKeeperEpisodes() ([]KeeperEpisode, error) {
	live := `o.status NOT IN (` + protocol.TerminalStatusSQLList() + `)`
	parked := live + ` AND COALESCE(o.queue_cause, '') <> ''`
	rows, err := db.Query(`
		SELECT d.origin_id, d.revision, d.episode_key, d.station_uid, d.core_node_name,
		       d.payload_code, d.opened_at, d.opened_total, d.threshold,
		       COUNT(o.id) FILTER (WHERE `+live+` AND o.parent_order_id IS NULL),
		       COALESCE((array_agg(o.queue_cause ORDER BY o.created_at, o.id) FILTER (WHERE `+parked+`))[1], ''),
		       COALESCE((array_agg(o.queue_reason ORDER BY o.created_at, o.id) FILTER (WHERE `+parked+`))[1], ''),
		       (array_agg(o.created_at ORDER BY o.created_at, o.id) FILTER (WHERE `+parked+`))[1]
		  FROM demand_origins d
		  LEFT JOIN orders o ON o.origin_id = d.origin_id
		 WHERE d.kind = $1 AND `+helpers.DemandOpenSQL("d")+`
		 GROUP BY d.origin_id`, protocol.EpisodeKindKanban)
	if err != nil {
		return nil, fmt.Errorf("list open keeper episodes: %w", err)
	}
	defer rows.Close()
	var out []KeeperEpisode
	for rows.Next() {
		var e KeeperEpisode
		if err := rows.Scan(&e.OriginID, &e.Revision, &e.EpisodeKey, &e.StationUID,
			&e.CoreNodeName, &e.PayloadCode, &e.OpenedAt, &e.OpenedTotal, &e.Threshold,
			&e.Asked, &e.OldestCause, &e.OldestReason, &e.OldestAt); err != nil {
			return nil, fmt.Errorf("scan open keeper episode: %w", err)
		}
		e.Kind = protocol.EpisodeKindKanban
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListOpenThresholdEpisodes returns every open Core-owned threshold episode.
// One line over ListOpenEpisodesOfKind — kept as a name because startupSweep and
// its tests read better asking for the thing they mean.
func (db *DB) ListOpenThresholdEpisodes() ([]DemandOrigin, error) {
	return db.ListOpenEpisodesOfKind(protocol.EpisodeKindThreshold)
}

// KanbanEpisodeForOrigin resolves an ask's origin to BOTH halves of the
// (group, carrier type) pair its open kanban episode names. Blank group and
// blank type mean "this origin is not an open kanban episode" — an ordinary
// answer, not an error.
//
// It is KanbanEpisodeOf's one read, so the two halves cannot disagree. The
// group keeps the keeper out of its own group when it sources: otherwise an ask
// to top a group up can pick a carrier standing in that group and deliver it to
// another position of the same group, a null trip that claims the carrier and
// re-opens the gap.
func (db *DB) KanbanEpisodeForOrigin(originID string) (groupNode, binType string, err error) {
	ep, err := db.KanbanEpisodeOf(originID)
	return ep.Group, ep.BinType, err
}

// KanbanEpisodeOf is that one read, with the group's sources in rank order
// riding it: the finder's whole view of a keeper's ask (plan.Finder), so a Pick pays
// one statement for the type, the fence and the sources. The zero value means this
// origin is no open kanban episode. The key names ids, and the names ride the read.
func (db *DB) KanbanEpisodeOf(originID string) (nodes.KanbanEpisode, error) {
	if originID == "" {
		// The blank-origin guard, and it must come BEFORE the query: origin_id is
		// a UUID column and Postgres errors on '' rather than returning no rows.
		return nodes.KanbanEpisode{}, nil
	}
	var (
		ep      nodes.KanbanEpisode
		sources []byte
	)
	qerr := db.QueryRow(`
		SELECT COALESCE(g.name, ''), COALESCE(bt.code, ''), COALESCE((
		         SELECT json_agg(s.source_node_id ORDER BY s.rank)
		           FROM kanban_sources s WHERE s.kanban_node_id = g.id), '[]')
		  FROM demand_origins d
		  LEFT JOIN nodes g ON g.id = NULLIF(split_part(d.episode_key, '|', 2), '')::bigint
		  LEFT JOIN bin_types bt ON bt.id = NULLIF(split_part(d.episode_key, '|', 3), '')::bigint
		 WHERE d.origin_id = $1 AND d.kind = $2 AND `+helpers.DemandOpenSQL("d"),
		originID, protocol.EpisodeKindKanban).Scan(&ep.Group, &ep.BinType, &sources)
	if errors.Is(qerr, sql.ErrNoRows) {
		return nodes.KanbanEpisode{}, nil
	}
	if qerr != nil {
		return nodes.KanbanEpisode{}, fmt.Errorf("kanban episode for origin %s: %w", originID, qerr)
	}
	if err := json.Unmarshal(sources, &ep.Sources); err != nil {
		return nodes.KanbanEpisode{}, fmt.Errorf("kanban episode for origin %s: sources: %w", originID, err)
	}
	return ep, nil
}

// GetDemandOrigin reads one episode back. Returns nil when absent.
//
// closed_by is read as a NullString: the column has no default, and NULL means
// "the sender did not say" (an older Edge, or a row older than the column),
// which is a different fact from "a notification path closed it".
func (db *DB) GetDemandOrigin(originID string) (*DemandOrigin, error) {
	var (
		o        DemandOrigin
		expected *int
		openedAt sql.NullTime
		closedAt *time.Time
		closedBy sql.NullString
	)
	err := db.QueryRow(`
		SELECT origin_id, revision, episode_key, kind, direction, trigger_kind,
		       trigger_ref, station_uid, process_id, core_node_name, payload_code,
		       opened_at, opened_total, threshold, expected_orders,
		       expected_reason, rerequest_count, discretionary, closed_at,
		       close_reason, closed_by
		  FROM demand_origins WHERE origin_id = $1`, originID).Scan(
		&o.OriginID, &o.Revision, &o.EpisodeKey, &o.Kind, &o.Direction, &o.Trigger,
		&o.TriggerRef, &o.StationUID, &o.ProcessID, &o.CoreNodeName, &o.PayloadCode,
		&openedAt, &o.OpenedTotal, &o.Threshold, &expected,
		&o.ExpectedUnknownReason, &o.RerequestCount, &o.Discretionary,
		&closedAt, &o.CloseReason, &closedBy)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get demand origin %s: %w", originID, err)
	}
	o.ExpectedOrders = expected
	o.OpenedAt = openedAt.Time // zero for a forecast, which has not opened
	o.ClosedAt = closedAt
	o.ClosedBy = closedBy.String
	return &o, nil
}

// nullIfEmpty writes SQL NULL for an empty string.
//
// closed_by has no default and must stay NULL when nobody said — "the sender
// did not tell us" is a different fact from "a notification path closed it",
// and writing ” would collapse them into one indistinguishable value.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ListDemandEpisodes returns episodes newest-first for the demand browser, each
// with its child-order count. The scope is open plus anything closed inside the
// window, not opened inside it: a long-open episode is the most important row,
// and a window on opened_at would drop it as it got worse. limit is a hard cap,
// not a page, and truncated says when it bit. The child count is a correlated
// subquery over the partial index idx_orders_origin_id, as in
// ListOpenEpisodeStates: nothing computed is stored.
// PIN: TestListDemandEpisodes_AForecastIsNotListed
func (db *DB) ListDemandEpisodes(since time.Time, limit int) (episodes []DemandEpisode, truncated bool, err error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := db.Query(`
		SELECT o.origin_id, o.revision, o.episode_key, o.kind, o.direction,
		       o.trigger_kind, o.trigger_ref, o.station_uid, o.process_id,
		       o.core_node_name, o.payload_code, o.opened_at, o.opened_total,
		       o.threshold, o.expected_orders, o.expected_reason,
		       o.rerequest_count, o.discretionary, o.closed_at, o.close_reason,
		       o.closed_by,
		       (SELECT COUNT(*) FROM orders c WHERE c.origin_id = o.origin_id)
		  FROM demand_origins o
		 WHERE `+helpers.DemandOpenSQL("o")+` OR (`+helpers.DemandSettledSQL("o")+` AND o.closed_at >= $1)
		 ORDER BY o.opened_at DESC
		 LIMIT $2`, since, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("list demand episodes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			e        DemandEpisode
			openedAt sql.NullTime
			closedAt *time.Time
			closedBy sql.NullString
		)
		// expected_orders and closed_by are scanned through nullable carriers
		// deliberately. Both have a NULL that MEANS something different from any
		// value they could hold — "the denominator is unknowable" and "the sender
		// did not say" — and a scan into a plain int or string would destroy that
		// here, before any renderer could tell the two apart.
		if err := rows.Scan(&e.OriginID, &e.Revision, &e.EpisodeKey, &e.Kind,
			&e.Direction, &e.Trigger, &e.TriggerRef, &e.StationUID, &e.ProcessID,
			&e.CoreNodeName, &e.PayloadCode, &openedAt, &e.OpenedTotal,
			&e.Threshold, &e.ExpectedOrders, &e.ExpectedUnknownReason,
			&e.RerequestCount, &e.Discretionary, &closedAt, &e.CloseReason,
			&closedBy, &e.Children); err != nil {
			return nil, false, fmt.Errorf("scan demand episode: %w", err)
		}
		e.OpenedAt = openedAt.Time // zero only for a forecast that settled unfired
		e.ClosedAt = closedAt
		e.ClosedBy = closedBy.String
		episodes = append(episodes, e)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("list demand episodes: %w", err)
	}

	// One row over the limit was requested so the cap can be REPORTED rather
	// than inferred. Asking for exactly `limit` leaves "got limit rows"
	// ambiguous between a full page and a truncated one.
	if len(episodes) > limit {
		return episodes[:limit], true, nil
	}
	return episodes, false, nil
}

// ListClosedBySince returns the closed_by value of every episode closed since
// `since`, with NULL preserved as the empty string.
//
// The sweep's share of closes climbing toward 100% means the notification paths
// have stopped firing. The raw values, not a GROUP BY, keep NULL as a third
// state all the way to the summariser, which counts it separately.
func (db *DB) ListClosedBySince(since time.Time) ([]string, error) {
	rows, err := db.Query(`
		SELECT closed_by FROM demand_origins
		 WHERE `+helpers.DemandSettledSQL("")+` AND closed_at >= $1`, since)
	if err != nil {
		return nil, fmt.Errorf("list closed_by: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var v sql.NullString
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("scan closed_by: %w", err)
		}
		out = append(out, v.String)
	}
	return out, rows.Err()
}

// KanbanBinTypeIDForOrigin resolves an ask's origin to the bin type ID its
// open kanban episode names. Nil means "not an open kanban episode", which
// is every other order in the plant.
//
// The episode key carries the type's code (readable in a log and a restore);
// ResolveStore takes an ID, and this is the one place the code is translated. A
// code that names no bin type (deleted under an open episode) returns nil, not
// an error: an untyped resolve, rather than refusing to place a carrier.
func (db *DB) KanbanBinTypeIDForOrigin(originID string) (*int64, error) {
	_, code, err := db.KanbanEpisodeForOrigin(originID)
	if err != nil || code == "" {
		return nil, err
	}
	bt, err := db.GetBinTypeByCode(code)
	if err != nil || bt == nil {
		if errors.Is(err, sql.ErrNoRows) || bt == nil {
			return nil, nil
		}
		return nil, fmt.Errorf("bin type %q for origin %s: %w", code, originID, err)
	}
	id := bt.ID
	return &id, nil
}
