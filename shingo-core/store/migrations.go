package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"

	"shingo/protocol/migrate"
	"shingocore/store/schema"
)

// migrateRenames idempotently renames old columns to vendor-neutral names.
// These run BEFORE the baseline DDL because CREATE TABLE IF NOT EXISTS would
// skip tables whose only divergence from current is column names — leaving the
// database wedged on the old schema with no way forward.
//
// Pre-baseline so we run against the connection pool, not a transaction.
// Each rename is its own transaction at the DDL level; partial failures
// are caught by the explicit error return.
func (db *DB) migrateRenames() error {
	renames := []struct{ table, oldCol, newCol string }{
		{"orders", "rds_order_id", "vendor_order_id"},
		{"orders", "rds_state", "vendor_state"},
		{"orders", "client_id", "station_id"},
		{"orders", "pickup_node", "source_node"},
		{"mission_telemetry", "pickup_node", "source_node"},
		{"outbox", "event_type", "msg_type"},
		{"outbox", "client_id", "station_id"},
	}
	for _, r := range renames {
		if schema.ColumnExists(db.DB, r.table, r.oldCol) {
			_, err := db.Exec(fmt.Sprintf(`ALTER TABLE %s RENAME COLUMN %s TO %s`, r.table, r.oldCol, r.newCol))
			if err != nil {
				return fmt.Errorf("rename %s.%s: %w", r.table, r.oldCol, err)
			}
		}
	}
	db.Exec(`DROP INDEX IF EXISTS idx_orders_rds`)
	db.Exec("UPDATE orders SET status='confirmed' WHERE status='completed'")
	return nil
}

// migrate runs column renames (for ancient databases), pre-baseline column
// adds for tables the baseline DDL indexes by a column that existed on no
// prior schema, the baseline DDL via the schema sub-package, then versioned
// migrations. Order matters: renames and column adds fix tables that the
// baseline CREATE ... IF NOT EXISTS would otherwise skip — without them,
// a CREATE INDEX in the baseline DDL that references a not-yet-added column
// fails before any versioned migration gets a chance to run.
func (db *DB) migrate() error {
	if err := db.migrateRenames(); err != nil {
		return fmt.Errorf("migrate renames: %w", err)
	}
	if err := db.migrateAddBaselineColumns(); err != nil {
		return fmt.Errorf("migrate add baseline columns: %w", err)
	}
	if err := schema.Apply(db.DB); err != nil {
		return err
	}
	// Versioned migrations run through the shared runner (protocol/migrate).
	// migrationList's entries have Verify taking schema.Querier; migrate.Querier
	// has the identical method set, so the wrap below is a closure, not a
	// rewrite — every verify predicate moves unchanged. Baseline 0: Core has
	// owned schema_migrations since v1, so there is nothing to seed.
	wrapped := make([]migrate.Migration, 0, len(migrationList()))
	for _, m := range migrationList() {
		m := m
		verify := m.verify
		wrapped = append(wrapped, migrate.Migration{
			Version: m.version,
			Name:    m.name,
			Fn:      m.fn,
			Verify: func(q migrate.Querier) bool {
				if verify == nil {
					return true
				}
				return verify(q)
			},
		})
	}
	return migrate.Run(db.DB, migrate.Postgres, 0, wrapped)
}

// migrateAddBaselineColumns idempotently adds columns the baseline DDL
// assumes-present (e.g. via a CREATE INDEX on the column) but which are
// not added by any versioned migration. Without this step, a DB created
// before the column landed in postgres_ddl.go's CREATE TABLE hits
// "column does not exist" inside schema.Apply, ahead of versioned
// migrations. Pre-baseline sibling of migrateRenames; same rationale.
//
// Pair with the schema-constant rule's reverse direction: whenever a
// column lands in postgres_ddl.go's CREATE TABLE for a table that
// already exists in production DBs, append it here. A pre-baseline ADD
// COLUMN IF NOT EXISTS is the minimum to keep old DBs starting.
func (db *DB) migrateAddBaselineColumns() error {
	adds := []struct{ table, column, ddl string }{
		{"bins", "payload_code", `ALTER TABLE bins ADD COLUMN IF NOT EXISTS payload_code TEXT NOT NULL DEFAULT ''`},
		{"cms_transactions", "payload_code", `ALTER TABLE cms_transactions ADD COLUMN IF NOT EXISTS payload_code TEXT NOT NULL DEFAULT ''`},
		{"demand_registry", "payload_code", `ALTER TABLE demand_registry ADD COLUMN IF NOT EXISTS payload_code TEXT NOT NULL DEFAULT ''`},
		{"lineside_buckets", "payload_code", `ALTER TABLE lineside_buckets ADD COLUMN IF NOT EXISTS payload_code TEXT NOT NULL DEFAULT ''`},
		// v21 adds core_node_name to lineside_buckets and drops node_id,
		// but the baseline DDL's CREATE INDEX idx_lineside_buckets_node_style
		// references core_node_name and runs ahead of versioned migrations.
		// Pre-baseline-add unblocks schema.Apply on plant DBs that still
		// carry the pre-v21 shape (Springfield, May 2026).
		{"lineside_buckets", "core_node_name", `ALTER TABLE lineside_buckets ADD COLUMN IF NOT EXISTS core_node_name TEXT NOT NULL DEFAULT ''`},
		// queue_code / queue_cause on orders: nullable companion columns to
		// queue_reason (the generated sentence). The baseline DDL now declares
		// them, so a fresh DB gets them from CREATE TABLE; a plant DB predating
		// them needs the pre-baseline add so the versioned migration's verify +
		// the order SELECT list (which reads both columns) don't fail ahead of
		// the migration pipeline.
		{"orders", "queue_code", `ALTER TABLE orders ADD COLUMN IF NOT EXISTS queue_code TEXT`},
		{"orders", "queue_cause", `ALTER TABLE orders ADD COLUMN IF NOT EXISTS queue_cause TEXT`},
		// origin_id / origin_class on orders: the demand grain's link from an
		// order back to the demand it served. The baseline declares both, and
		// the baseline ALSO declares idx_orders_origin_id over origin_id — an
		// index that runs inside schema.Apply, ahead of versioned migrations.
		// On a plant DB predating v59 that index would hit "column does not
		// exist" and stop startup before migration 59 ever ran. This is the
		// same shape as the misplaced code/ref index that already cost us
		// once: fine on a fresh install, broken at the plant.
		{"orders", "origin_id", `ALTER TABLE orders ADD COLUMN IF NOT EXISTS origin_id UUID`},
		{"orders", "origin_class", `ALTER TABLE orders ADD COLUMN IF NOT EXISTS origin_class TEXT NOT NULL DEFAULT ''`},
		// station_uid on edge_registry: the identity v66 introduces. THE SAME
		// SHAPE AS origin_id ABOVE, AND CAUGHT THE SAME WAY — the baseline
		// declares edge_registry_station_uid_key over the column, that index
		// runs inside schema.Apply ahead of every versioned migration, and on
		// any database predating v66 it fails with `column "station_uid" does
		// not exist` and stops startup before v66 can add it.
		//
		// VERIFIED RED. TestSchemaConvergesAcrossVintages failed on all three
		// vintages with exactly that error before this line existed. That is
		// the third time this class has been caught by that test and the
		// second time it would otherwise have reached a plant, which is why
		// the rule is written down at the head of this function rather than
		// remembered.
		//
		// ONLY station_uid, not all five of v66's columns, and the distinction
		// is the rule's actual content: this list exists for columns the
		// BASELINE ASSUMES PRESENT, not for every new column. display_name,
		// bound_instance, prev_instance and bound_at are referenced by no
		// baseline statement, so schema.Apply never touches them and v66 adds
		// them in the ordinary way. Adding them here too would work and would
		// obscure which one is load-bearing.
		{"edge_registry", "station_uid", `ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS station_uid TEXT NOT NULL DEFAULT ''`},
	}
	for _, a := range adds {
		if !schema.TableExists(db.DB, a.table) {
			continue
		}
		if _, err := db.Exec(a.ddl); err != nil {
			return fmt.Errorf("add %s.%s: %w", a.table, a.column, err)
		}
	}
	return nil
}

// migration is one numbered, tracked schema change.
//
// fn is the apply function — runs inside a per-version transaction
// alongside the schema_migrations row insert (see protocol/migrate's Run).
//
// verify is the post-condition check — given a Querier, returns true
// iff the schema state the migration is supposed to produce is
// actually present. Run on startup BEFORE the schema_migrations gate:
// if a row says "applied" but verify returns false, the runner deletes
// the row and re-applies the migration. Catches:
//
//   - Prior incomplete deploys that recorded the version row but
//     didn't commit DDL (the ALN_001-class scenario the transactional
//     wrap above prevents going forward but can't retroactively undo).
//   - Operator-induced drift: someone DROPped a column, or restored
//     a backup that predates the migration, leaving schema_migrations
//     ahead of actual schema.
//
// verify may be nil — for migrations whose post-condition is data-
// shaped (telemetry backfill) or trivial-or-noisy (boolean type
// conversions, drops). Nil verify means "trust schema_migrations" —
// same behavior as pre-self-heal.
//
// Implementation note: verify must be cheap. It runs on every Core
// startup for every applied migration. A single information_schema
// query is fine; a full table scan is not.
type migration struct {
	version int
	name    string
	fn      func(tx *sql.Tx) error
	verify  func(q schema.Querier) bool
}

// The versioned migrations themselves run through the shared runner in
// shingo/protocol/migrate (see migrate()'s tail), which carries the two
// correctness layers this file used to own:
//
//  1. **Transactional invariant**: each migration's DDL/DML AND its
//     schema_migrations row insert commit in the same transaction. Either
//     both land or neither does. Closes the "DDL committed but version row
//     missing" and "version row committed but DDL silently no-op'd"
//     failure modes.
//
//  2. **Self-heal-on-startup**: for migrations with a non-nil verify,
//     check the post-condition before trusting the schema_migrations
//     gate. If the row says "applied" but verify reports the state is
//     not present, delete the row and re-apply. Recovers plant DBs
//     from prior-bug damage and from operator drift without needing
//     manual SQL.
//
// Migrations also use `ALTER TABLE ... ADD COLUMN IF NOT EXISTS` style
// so PostgreSQL itself enforces apply-once idempotency, not a Go-side
// schema.ColumnExists check that can lie under connection-pool /
// search_path edge cases.
// latestMigrationVersion is the highest migration version, derived from the
// migration list at package init — one write, before any goroutine that could
// race it exists. This used to be assigned inside runVersionedMigrations,
// which made it a side effect of migrating: concurrent store.Opens (two
// parallel tests, schemadump 2026-09-17) raced the write, and a process that
// cloned a ready template and migrated nothing read 0 — a trap two callers
// had comments working around.
var latestMigrationVersion int

func init() {
	if ms := migrationList(); len(ms) > 0 {
		latestMigrationVersion = ms[len(ms)-1].version
	}
}

// LatestMigrationVersion returns the highest schema migration version this
// build defines. It is derived from the migration list (not a hand-maintained
// constant), so it can never drift from the migrations themselves.
func LatestMigrationVersion() int { return latestMigrationVersion }

// verifyV15BinTransitState checks that BOTH the synthetic _TRANSIT
// node row AND the bins.anomaly_at column are present. v15 is the only
// migration that touches more than one piece of schema, so the verify
// is a small composite rather than a one-liner.
func verifyV15BinTransitState(q schema.Querier) bool {
	if !schema.ColumnExists(q, "bins", "anomaly_at") {
		return false
	}
	var exists bool
	q.QueryRow(`SELECT EXISTS (SELECT 1 FROM nodes WHERE name='_TRANSIT' AND is_synthetic=true)`).Scan(&exists)
	return exists
}

// v1BooleanColumns converts INTEGER boolean columns to native BOOLEAN.
func v1BooleanColumns(tx *sql.Tx) error {
	conversions := []struct{ table, column, defVal string }{
		{"nodes", "is_synthetic", "false"},
		{"nodes", "enabled", "true"},
		{"node_types", "is_synthetic", "false"},
		{"bins", "manifest_confirmed", "false"},
		{"bins", "locked", "false"},
	}
	for _, c := range conversions {
		if !schema.TableExists(tx, c.table) || !schema.ColumnExists(tx, c.table, c.column) {
			continue
		}
		if schema.ColumnType(tx, c.table, c.column) == "boolean" {
			continue
		}
		if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT`, c.table, c.column)); err != nil {
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s TYPE BOOLEAN USING %s != 0`, c.table, c.column, c.column)); err != nil {
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s`, c.table, c.column, c.defVal)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_bins_locked`); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_bins_locked ON bins(locked) WHERE locked = true`); err != nil {
		return err
	}
	return nil
}

// v2DepthColumn adds a depth column to nodes and migrates data from node_properties.
func v2DepthColumn(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE nodes ADD COLUMN IF NOT EXISTS depth INTEGER`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE nodes SET depth = CAST(np.value AS INTEGER)
		FROM node_properties np
		WHERE np.node_id = nodes.id AND np.key = 'depth' AND nodes.depth IS NULL`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM node_properties WHERE key = 'depth'`); err != nil {
		return err
	}
	return nil
}

// v3DropDeadColumns removes columns that are no longer used.
func v3DropDeadColumns(tx *sql.Tx) error {
	drops := []struct{ table, column string }{
		{"orders", "source_node_id"},
		{"orders", "dest_node_id"},
		{"orders", "factory_id"},
		{"edge_registry", "factory_id"},
	}
	for _, d := range drops {
		if !schema.TableExists(tx, d.table) {
			continue
		}
		if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s DROP COLUMN IF EXISTS %s`, d.table, d.column)); err != nil {
			return err
		}
	}
	return nil
}

// v4DropOrderPayloadID removes the vestigial payload_id column from orders.
func v4DropOrderPayloadID(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE orders DROP COLUMN IF EXISTS payload_id`)
	return err
}

// v18OrderSkipAutoConfirm adds skip_auto_confirm to orders so side-cycle
// L1/U1 orders can opt out of Core's reconciliation auto-confirm sweep.
func v18OrderSkipAutoConfirm(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS skip_auto_confirm BOOLEAN NOT NULL DEFAULT false`)
	return err
}

// v19PromoteRetrieveEmptyOrderType moves the retrieve_empty signal off the
// payload_desc free-text field and onto a first-class OrderType value. Before
// this migration, retrieve_empty orders had order_type='retrieve' and
// payload_desc='retrieve_empty' (a magic string sniffed by planner + scanner).
// After: order_type='retrieve_empty' and payload_desc cleared on those rows
// so the column reverts to its single purpose (operator-supplied note).
//
// Historical rows in mission_telemetry and other denormalized order_type
// columns are intentionally NOT backfilled — telemetry is read-only stats
// and the inconsistency doesn't affect behavior. New rows written post-
// migration will carry the correct OrderType going forward. See
// SHINGO_TODO.md "Refactor: collapse single-bin OrderTypes" for the larger
// follow-up that would obviate this column entirely.
func v19PromoteRetrieveEmptyOrderType(tx *sql.Tx) error {
	_, err := tx.Exec(`UPDATE orders SET order_type = 'retrieve_empty', payload_desc = '' WHERE payload_desc = 'retrieve_empty' AND order_type = 'retrieve'`)
	return err
}

// v20UOPThresholdReplenishment adds the two columns the UOP-threshold
// C-push architecture needs at Core:
//
//   - lineside_buckets.payload_code lets SystemUOPForPayload sum bins
//     and buckets for the same payload. Edge populates this at capture
//     time from the order context. No SQL backfill — Springfield is a
//     fresh install and no plant has the pre-feature row shape that
//     would need one. If/when a future plant needs backfill, design
//     then with bin_uop_audit correlation (each capture event records
//     the bin's order_id and payload_code, so joining gives correct
//     attribution).
//
//   - demand_registry.replenish_uop_threshold is the per-(loader,
//     payload) trigger value. SyncRegistry persists it; the threshold
//     monitor compares combined in-loop UOP against it on every bin
//     update / bucket delta apply. Default 0 = opt-out (Core never
//     monitors that pair, legacy bin-count at Edge preserved).
func v20UOPThresholdReplenishment(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE lineside_buckets ADD COLUMN IF NOT EXISTS payload_code TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add lineside_buckets.payload_code: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_lineside_buckets_payload ON lineside_buckets(payload_code)`); err != nil {
		return fmt.Errorf("create idx_lineside_buckets_payload: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE demand_registry ADD COLUMN IF NOT EXISTS replenish_uop_threshold INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add demand_registry.replenish_uop_threshold: %w", err)
	}
	return nil
}

// v21LinesideBucketsCoreNodeName rewrites lineside_buckets so the
// node_id BIGINT column is replaced with core_node_name TEXT. Round-3
// Obs 8 — the int64 namespace mix between Edge and Core was the
// source of cross-plant attribution drift.
//
// The migration drops the old column, the unique constraint on
// (station, node_id, ...), and the (node_id, style_id) index, then
// adds the new column / constraint / index. Existing rows lose their
// node attribution — that's intentional and aligned with the SME doc's
// post-deploy TRUNCATE step: bad data from the pre-fix days is not
// recoverable (we don't know which CoreNodeName the int64 was supposed
// to mean), and the next capture/drain cycle from Edge re-populates
// the table cleanly using the new wire shape. Operators run the
// TRUNCATE explicitly after deploy; the migration is a pure schema
// change.
//
// CASCADE is required on the UNIQUE drop because the auto-generated
// constraint name embeds the column list; we drop it by introspecting
// pg_constraint and using ALTER TABLE ... DROP CONSTRAINT.
func v21LinesideBucketsCoreNodeName(tx *sql.Tx) error {
	// 1. Drop the old UNIQUE constraint (it references node_id).
	if _, err := tx.Exec(`
		DO $$
		DECLARE c RECORD;
		BEGIN
			FOR c IN
				SELECT con.conname
				FROM pg_constraint con
				JOIN pg_class rel ON rel.oid = con.conrelid
				WHERE rel.relname = 'lineside_buckets'
				  AND con.contype = 'u'
			LOOP
				EXECUTE 'ALTER TABLE lineside_buckets DROP CONSTRAINT ' || quote_ident(c.conname);
			END LOOP;
		END $$`); err != nil {
		return fmt.Errorf("drop lineside_buckets unique constraint: %w", err)
	}

	// 2. Drop the old idx_lineside_buckets_node_style (was on node_id, style_id).
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_lineside_buckets_node_style`); err != nil {
		return fmt.Errorf("drop idx_lineside_buckets_node_style: %w", err)
	}

	// 3. Drop the old node_id column.
	if _, err := tx.Exec(`ALTER TABLE lineside_buckets DROP COLUMN IF EXISTS node_id`); err != nil {
		return fmt.Errorf("drop lineside_buckets.node_id: %w", err)
	}

	// 4. Add core_node_name. NOT NULL with a DEFAULT '' so existing
	//    orphaned rows (about to be TRUNCATEd by the operator post-deploy)
	//    don't break the column add. IF NOT EXISTS because schema.Apply
	//    on a fresh DB created the new shape ahead of the migration
	//    pipeline.
	if _, err := tx.Exec(`ALTER TABLE lineside_buckets ADD COLUMN IF NOT EXISTS core_node_name TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add lineside_buckets.core_node_name: %w", err)
	}

	// 5. Recreate the unique constraint and the supporting index on
	//    the new column. The constraint add is wrapped in a guard so a
	//    fresh DB (where schema.Apply already installed the new shape's
	//    UNIQUE) skips this branch — postgres has no "ADD CONSTRAINT
	//    IF NOT EXISTS" syntax.
	if _, err := tx.Exec(`DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint con
				JOIN pg_class rel ON rel.oid = con.conrelid
				WHERE rel.relname = 'lineside_buckets'
				  AND con.contype = 'u'
			) THEN
				ALTER TABLE lineside_buckets ADD CONSTRAINT lineside_buckets_station_core_node_pair_style_part_key UNIQUE (station, core_node_name, pair_key, style_id, part_number);
			END IF;
		END $$`); err != nil {
		return fmt.Errorf("add lineside_buckets unique constraint: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_lineside_buckets_node_style ON lineside_buckets(core_node_name, style_id)`); err != nil {
		return fmt.Errorf("create idx_lineside_buckets_node_style: %w", err)
	}

	// 6. Clear the bucket-scope inventory_delta_dedup rows. The pre-fix
	//    scope_key was "<NodeID>|<PairKey>|<StyleID>|<PartNumber>";
	//    post-fix it is "<CoreNodeName>|<PairKey>|<StyleID>|<PartNumber>".
	//    Leaving the old keys behind risks an out-of-order replay
	//    shadowing a new key whose last_seq is genuinely lower.
	//    Idempotent: a fresh DB has no rows to delete.
	if _, err := tx.Exec(`DELETE FROM inventory_delta_dedup WHERE scope_kind = 'bucket'`); err != nil {
		return fmt.Errorf("clear bucket dedup rows: %w", err)
	}
	return nil
}

// v22BinDeltaEpoch extends the bin-side delta plumbing with an epoch
// number tied to the bin's load-lifecycle. Before this, the
// inventory_delta_dedup PK was (station, scope_kind, scope_key); the
// dedup row outlived any single load of a bin so a stale Edge seq
// counter (deploy reset, restore from backup, cache loss) could poison
// the next load's delta stream — Core silently dropped Edge's deltas
// as "already-applied replays" against the prior load's last_seq.
//
// Two related changes:
//
//  1. bins.delta_epoch column, default 1. SetForProduction and
//     ClearForReuseTx bump it on every Core-controlled lifecycle
//     transition. The bin's identity persists across loads; epoch
//     labels each load distinctly.
//
//  2. inventory_delta_dedup PK gains an epoch column. Pre-existing
//     rows are backfilled to epoch=0 so they don't shadow the
//     post-migration first deltas (which arrive at epoch >= 1).
//
// Buckets are untouched here — bucket scope deltas carry epoch=0 on
// the wire, and Core handles bucket dedup cleanup via the existing
// qty→0 GC + admin-delete paths (see store/inventory/inventory.go
// DeleteLinesideBucket). Bucket lifecycle is Edge-observed (qty
// zeroing), not Core-controlled, which doesn't map cleanly to the
// epoch-on-load model. If buckets ever exhibit the same drift class,
// a separate migration can add bucket-side epoch with bucket-life
// boundaries chosen at that time.
func v22BinDeltaEpoch(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bins ADD COLUMN IF NOT EXISTS delta_epoch BIGINT NOT NULL DEFAULT 1`); err != nil {
		return fmt.Errorf("add bins.delta_epoch: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE inventory_delta_dedup ADD COLUMN IF NOT EXISTS epoch BIGINT NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add inventory_delta_dedup.epoch: %w", err)
	}
	// PK swap: drop the (station, scope_kind, scope_key) PK and add
	// the (station, scope_kind, scope_key, epoch) PK. Existing rows
	// keep their epoch=0 default. Postgres has no atomic "swap PK"
	// in one statement — drop + add. The pg_constraint check guards
	// idempotency on re-run.
	if _, err := tx.Exec(`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'inventory_delta_dedup_pkey'
			) THEN
				ALTER TABLE inventory_delta_dedup DROP CONSTRAINT inventory_delta_dedup_pkey;
			END IF;
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint con
				JOIN pg_class rel ON rel.oid = con.conrelid
				WHERE rel.relname = 'inventory_delta_dedup'
				  AND con.contype = 'p'
			) THEN
				ALTER TABLE inventory_delta_dedup ADD PRIMARY KEY (station, scope_kind, scope_key, epoch);
			END IF;
		END $$`); err != nil {
		return fmt.Errorf("swap inventory_delta_dedup PK to include epoch: %w", err)
	}
	return nil
}

// v7DropDefaultManifestJSON removes the vestigial default_manifest_json column.
func v7DropDefaultManifestJSON(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE payloads DROP COLUMN IF EXISTS default_manifest_json`)
	return err
}

// v6LegacyConsolidation runs all legacy (previously unversioned) migrations once.
// Each sub-migration is idempotent to handle databases of any age.
func v6LegacyConsolidation(tx *sql.Tx) error {
	if err := migrateNodeTypes(tx); err != nil {
		return fmt.Errorf("node types: %w", err)
	}
	if err := migrateShallowLanes(tx); err != nil {
		return fmt.Errorf("shallow lanes: %w", err)
	}
	if err := migrateVendorLocation(tx); err != nil {
		return fmt.Errorf("vendor location: %w", err)
	}
	if err := migrateIsSynthetic(tx); err != nil {
		return fmt.Errorf("is_synthetic: %w", err)
	}
	if err := migrateDropCapacity(tx); err != nil {
		return fmt.Errorf("drop capacity: %w", err)
	}
	if err := migrateDropNodeType(tx); err != nil {
		return fmt.Errorf("drop node_type: %w", err)
	}
	if err := migrateCMSTransactions(tx); err != nil {
		return fmt.Errorf("cms transactions: %w", err)
	}
	if err := migrateStepsJSON(tx); err != nil {
		return fmt.Errorf("steps_json: %w", err)
	}
	if err := migrateBinClaiming(tx); err != nil {
		return fmt.Errorf("bin claiming: %w", err)
	}
	if err := migrateDeliveryNodeIndex(tx); err != nil {
		return fmt.Errorf("delivery node index: %w", err)
	}
	if err := migrateBinsCommandCenter(tx); err != nil {
		return fmt.Errorf("bins command center: %w", err)
	}
	return nil
}

// --- Legacy migrations (idempotent, retained for v6 consolidation) ---

func migrateStepsJSON(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS steps_json TEXT NOT NULL DEFAULT ''`)
	return err
}

func migrateVendorLocation(tx *sql.Tx) error {
	if !schema.ColumnExists(tx, "nodes", "vendor_location") {
		return nil
	}
	if _, err := tx.Exec(`UPDATE nodes SET name = vendor_location WHERE (name = '' OR name IS NULL) AND vendor_location != ''`); err != nil {
		return err
	}
	_, err := tx.Exec(`ALTER TABLE nodes DROP COLUMN IF EXISTS vendor_location`)
	return err
}

func migrateIsSynthetic(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE nodes ADD COLUMN IF NOT EXISTS is_synthetic BOOLEAN NOT NULL DEFAULT false`); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE nodes SET is_synthetic = true WHERE node_type_id IN (SELECT id FROM node_types WHERE is_synthetic = true) AND is_synthetic = false`)
	return err
}

func migrateDropCapacity(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE nodes DROP COLUMN IF EXISTS capacity`)
	return err
}

func migrateDropNodeType(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE nodes DROP COLUMN IF EXISTS node_type`)
	return err
}

// migrateCMSTransactions is the pre-v6 rename path: `direction` became
// `txn_type` and `quantity` became `delta`. It is NOT a no-op — a database old
// enough to carry those names cannot read the current schema without it.
//
// It still ADDS qty_before and qty_after, which v101 then drops. That is churn
// on a fresh database (two ALTERs at first startup) and it is deliberate: this
// function's job is to bring an ancient vintage up to the shape the migrations
// AFTER it expect, and v101 is one of those. Editing it to skip them would make
// it describe today's schema rather than the one it hands off to, which is how
// a historical migration stops being replayable.
func migrateCMSTransactions(tx *sql.Tx) error {
	if !schema.TableExists(tx, "cms_transactions") {
		return nil
	}
	if schema.ColumnExists(tx, "cms_transactions", "txn_type") {
		return nil
	}
	if schema.ColumnExists(tx, "cms_transactions", "direction") {
		if _, err := tx.Exec(`ALTER TABLE cms_transactions RENAME COLUMN direction TO txn_type`); err != nil {
			return err
		}
	}
	if schema.ColumnExists(tx, "cms_transactions", "quantity") {
		if _, err := tx.Exec(`ALTER TABLE cms_transactions RENAME COLUMN quantity TO delta`); err != nil {
			return err
		}
	}
	newCols := []struct{ name, def string }{
		{"qty_before", "INTEGER NOT NULL DEFAULT 0"},
		{"qty_after", "INTEGER NOT NULL DEFAULT 0"},
		{"bin_label", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range newCols {
		if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE cms_transactions ADD COLUMN IF NOT EXISTS %s %s`, c.name, c.def)); err != nil {
			return err
		}
	}
	return nil
}

func migrateBinClaiming(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bins ADD COLUMN IF NOT EXISTS claimed_by BIGINT REFERENCES orders(id)`); err != nil {
		return err
	}
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS bin_id BIGINT REFERENCES bins(id)`)
	return err
}

func migrateDeliveryNodeIndex(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_orders_delivery_node ON orders(delivery_node)`)
	return err
}

// v25SlotClaiming adds the store dual of bins.claimed_by: a per-node
// destination claim so two orders can't be dispatched into the same slot.
// Before this, slot selection relied on a non-atomic check keyed on
// orders.delivery_node, which (a) two near-simultaneous releases could both
// pass and (b) never saw a multi-leg order's intermediate drop-off (its
// delivery_node is the final leg). The node-level claim closes both: it's an
// atomic CAS on the actual destination node, wherever it sits in the route.
// Mirrors migrateBinClaiming. The partial index keeps "is this slot claimed"
// lookups cheap without indexing the unclaimed majority.
func v25SlotClaiming(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE nodes ADD COLUMN IF NOT EXISTS claimed_by BIGINT REFERENCES orders(id)`); err != nil {
		return fmt.Errorf("add nodes.claimed_by: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_nodes_claimed_by ON nodes(claimed_by) WHERE claimed_by IS NOT NULL`); err != nil {
		return fmt.Errorf("create idx_nodes_claimed_by: %w", err)
	}
	return nil
}

func v26OrderSiblingUUID(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS sibling_order_uuid TEXT NOT NULL DEFAULT ''`)
	return err
}

func v45OrderSourceIntent(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS source_intent TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	// Backfill from order_type so in-flight orders keep the right sourcing intent
	// across the deploy window; new orders are stamped at intake. Mirrors
	// dispatch.SourceIntentForType exactly: retrieve_empty→empty, move→local,
	// everything else (retrieve, store, complex, …)→'' (full/default). Store is
	// deliberately NOT 'local' — it self-sources and must stay non-exempt from
	// the scanner payload guard.
	_, err := tx.Exec(`UPDATE orders SET source_intent = CASE order_type
		WHEN 'retrieve_empty' THEN 'empty'
		WHEN 'move' THEN 'local'
		ELSE '' END`)
	return err
}

func v47OrderRemainingUOP(tx *sql.Tx) error {
	// NULLABLE, no default: NULL = "no sync" (plain claim), a positive value syncs
	// the bin manifest at the (now scanner-side) claim. No backfill — in-flight
	// orders claimed at intake before this deploy, so NULL is correct for them.
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS remaining_uop INTEGER`)
	return err
}

// v77CompoundSealedness adds orders.open_for_children: whether a compound
// parent may still gain children.
//
// NO BACKFILL, and that is the ruling rather than a shortcut. v46 backfilled
// because its column REPLACED a heuristic (steps_json != "") that was already
// classifying live orders, so the column had to reproduce an existing answer.
// There is no prior answer here - nothing has ever asked this question - and
// the default is not merely the safe choice, it is the TRUE one: every compound
// writes all of its children in a single transaction (dispatch's issueLegsTx)
// and never adds more, so every parent currently in `reshuffling` genuinely is
// sealed. `DEFAULT false` states that fact about every existing row; a backfill
// would state it twice.
//
// The polarity is the point. Named for the exception so the safe state is the
// zero value on BOTH sides: false in Postgres, false for a bare orders.Order in
// Go. Openness cannot be inherited by omission in either language - it has to be
// written on purpose, which is what the fold will do. A `sealed ... DEFAULT
// true` column would have put the dangerous reading in Go's zero value, where
// forgetting produces it.
//
// Additive and non-breaking on its own: nothing reads the column in this
// migration's commit, so a Core rolled back across it loses a column nothing
// consulted.
func v77CompoundSealedness(tx *sql.Tx) error {
	_, err := tx.Exec(
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS open_for_children BOOLEAN NOT NULL DEFAULT false`)
	return err
}

// v80OrderBinsOneRowPerBin dedupes order_bins and makes its documented grain a
// constraint.
//
// ── THE GRAIN WAS ALWAYS "ONE ROW PER CLAIMED BIN" ────────────────────────
//
// UpdateOrderBinDestNode is written against it in so many words — it keys on the
// bin because "the junction has one row per claimed bin, so the bin is its
// natural grain" — and binForStep reads the first row matching a step index as
// if it were the only one. Nothing enforced it. InsertOrderBin was a bare INSERT,
// so every re-run of an allocation added the same row again.
//
// It only shows up when an order retries, and it grows with the retry. Measured
// on the lane-stress rig 2026-08-13, during a window in which five demands were
// stuck in a re-drive loop: 2,472 junction rows for a handful of orders, 450 of
// them identical for one (order, step, bin). Behaviour was unaffected — the
// first match wins and every duplicate is the same row — so this is write
// amplification and a forensics hazard rather than a wrong answer. Left alone it
// grows without bound for as long as an order is stuck, which is exactly when
// somebody is reading the table to find out why.
//
// ── DEDUPE KEEPS THE OLDEST, NOT THE NEWEST ───────────────────────────────
//
// The rows are identical in everything but id, so the choice cannot change an
// answer; the oldest is kept because it is the one binForStep has been returning
// (ListOrderBins orders by step_index and the scan takes the first match), so
// nothing that reads this table sees a different row after the migration than
// before it.
//
// The constraint is the point. With it, InsertOrderBin can be an upsert and the
// duplicate cannot come back — a later reader adding a second insert path gets a
// conflict instead of silent growth.
// The table is v9's, so it exists by the time this runs on every database that
// reaches v86 — no existence guard, which would be dead code that looked
// load-bearing.
//
// SUPERSEDED BY v173, which ends one row per (order, bin): an order's carts are
// a row per LIFT, and a relayed cart is lifted twice. On a database v173 has
// shaped (order_bins.drop_step exists) this step does nothing — running it
// would delete every relay's second row and restore the index v173 dropped.
// Its post-condition says the same (migrationList, v86).
func v80OrderBinsOneRowPerBin(tx *sql.Tx) error {
	if schema.ColumnExists(tx, "order_bins", "drop_step") {
		return nil
	}
	if _, err := tx.Exec(`
		DELETE FROM order_bins a
		 USING order_bins b
		 WHERE a.order_id = b.order_id AND a.bin_id = b.bin_id AND a.id > b.id`); err != nil {
		return err
	}
	_, err := tx.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS order_bins_order_bin_uniq
		    ON order_bins (order_id, bin_id)`)
	return err
}

func v46OrderCoordinated(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS coordinated BOOLEAN NOT NULL DEFAULT false`); err != nil {
		return err
	}
	// Backfill = (steps_json != '') — reproduces IsCoordinated's pre-column
	// semantics EXACTLY (StepsJSON != "" ⟺ coordinated), so no in-flight order
	// changes its dispatch tail across the deploy. New orders are stamped at intake
	// (complex intake → true, everything else → false). Idempotent: a re-run
	// recomputes the same value; steps_json is NOT NULL DEFAULT '' so the guard is
	// just defensive.
	_, err := tx.Exec(`UPDATE orders SET coordinated = (steps_json IS NOT NULL AND steps_json != '')`)
	return err
}

// v27Dashboards creates the dashboards table backing the floor display
// platform. Mirrors the baseline DDL in schema/postgres_ddl.go. A dashboard
// is a saved, station-scoped view of Core's live data (task board today,
// other kinds later) rendered chromeless for wall monitors. Idempotent
// CREATE ... IF NOT EXISTS so fresh DBs (which got the table from the
// baseline) and upgraded DBs both converge.
func v27Dashboards(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS dashboards (
		id            BIGSERIAL PRIMARY KEY,
		name          TEXT NOT NULL,
		kind          TEXT NOT NULL DEFAULT 'task-board',
		stations_json TEXT NOT NULL DEFAULT '[]',
		config_json   TEXT NOT NULL DEFAULT '{}',
		enabled       BOOLEAN NOT NULL DEFAULT true,
		sort_order    INTEGER NOT NULL DEFAULT 0,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	return err
}

// v28BinUOPAuditEnrich promotes bin_uop_audit to the first-class inventory
// event log (inventory refactor §16 PR 2). Adds node_id / station / detail
// JSONB and a (op, applied_at DESC) index for op-filtered timelines such as
// the footprint loaded/unloaded velocity query (§16 PR 1). Additive only —
// existing rows get NULL node_id/detail and ” station. ADD COLUMN IF NOT
// EXISTS is apply-once-idempotent.
func v28BinUOPAuditEnrich(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE bin_uop_audit ADD COLUMN IF NOT EXISTS node_id BIGINT`,
		`ALTER TABLE bin_uop_audit ADD COLUMN IF NOT EXISTS station TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE bin_uop_audit ADD COLUMN IF NOT EXISTS detail JSONB`,
		`CREATE INDEX IF NOT EXISTS idx_bin_uop_audit_op_time ON bin_uop_audit(op, applied_at DESC)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(ledgerSQL(tx, s)); err != nil {
			return fmt.Errorf("v28 bin_uop_audit enrich: %w", err)
		}
	}
	return nil
}

// v29MissionRobotAlarms adds the per-mission robot-alarm snapshot column
// (Q-026). When a mission ends FAILED, the active robot_alarm_log codes in its
// window are snapshotted here as a JSON array of {code,severity,desc,…} so the
// failure Pareto can classify the real hardware fault. Additive; existing rows
// get NULL.
func v29MissionRobotAlarms(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE mission_telemetry ADD COLUMN IF NOT EXISTS robot_alarms_json JSONB`); err != nil {
		return fmt.Errorf("v29 mission_telemetry.robot_alarms_json: %w", err)
	}
	return nil
}

// v30CellConfig creates cell_config — the operator-defined grouping of
// production Processes into named cells (Phase E, Q-025). cell_id is the
// operator-chosen key (e.g. "SNF2"); station ties the cell to its
// cell_part_events stream (cell_part_events.cell_id = station). primary and
// sub process ids match cell_part_events.process_id (the Process grain). The
// sub list is JSONB rather than BIGINT[] because the pgx/database-sql path has
// no array scanner and the codebase's array idiom is JSONB (cf. *_json
// columns). No seed data — cells are configured per plant via /admin/cells.
func v30CellConfig(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS cell_config (
			cell_id            TEXT PRIMARY KEY,
			station            TEXT NOT NULL,
			primary_process_id BIGINT NOT NULL,
			sub_process_ids    JSONB NOT NULL DEFAULT '[]'::jsonb,
			display_name       TEXT NOT NULL DEFAULT '',
			updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS cell_config_station_idx ON cell_config (station)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v30 cell_config: %w", err)
		}
	}
	return nil
}

// v31PayloadRobotGroup adds payloads.robot_group — the SEER robot-dispatch group
// the dispatcher stamps onto SetOrderRequest.Group for moves of this payload.
// Default ” = unset = SEER's own default robot assignment (backward-compatible).
func v31PayloadRobotGroup(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE payloads ADD COLUMN IF NOT EXISTS robot_group TEXT NOT NULL DEFAULT ''`)
	return err
}

// v32DowntimeEvents creates downtime_events (partitioned monthly by started_at)
// and downtime_event_dedup for the G9 persisted-downtime pipeline. Same shape
// as cell_part_events: append-only event log + small dedup guard. Index on
// (station, started_at) mirrors the heartbeat query pattern.
func v32DowntimeEvents(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS downtime_events (
			id              BIGSERIAL,
			station         TEXT    NOT NULL,
			plc_name        TEXT    NOT NULL,
			reason          TEXT    NOT NULL DEFAULT '',
			started_at      TIMESTAMPTZ NOT NULL,
			ended_at        TIMESTAMPTZ,
			duration_ms     BIGINT  NOT NULL DEFAULT 0,
			edge_event_id   BIGINT  NOT NULL DEFAULT 0
		) PARTITION BY RANGE (started_at)`,
		`CREATE INDEX IF NOT EXISTS idx_downtime_events_station_time ON downtime_events (station, started_at)`,
		`CREATE TABLE IF NOT EXISTS downtime_event_dedup (
			station         TEXT    NOT NULL,
			edge_event_id   BIGINT NOT NULL,
			applied_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (station, edge_event_id)
		)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v32 downtime_events: %w", err)
		}
	}
	return nil
}

// v33EdgeCells creates the auto-derived cell catalog (Q-034). One row per
// (station, cell_label) — a cell is a PLC the edge reported. bindings is the
// JSONB array of its process tuples. last_seen + stale track reconciliation:
// upserts refresh last_seen and clear stale; cells absent from a newer catalog
// are marked stale rather than deleted (the scenesync ghost lesson — keep
// history visible).
func v33EdgeCells(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS edge_cells (
			station     TEXT        NOT NULL,
			cell_label  TEXT        NOT NULL,
			bindings    JSONB       NOT NULL DEFAULT '[]'::jsonb,
			first_seen  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			last_seen   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			stale       BOOLEAN     NOT NULL DEFAULT FALSE,
			PRIMARY KEY (station, cell_label)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_edge_cells_station ON edge_cells (station)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v33 edge_cells: %w", err)
		}
	}
	return nil
}

// v34BinLoaderAggregate creates the Core-owned bin-loader aggregate (loader
// refactor cutover). See the migration-list comment for the design. All three
// tables are additive and have no runtime reader until the LoaderStore cutover,
// so applying this on a live plant changes no behavior.
func v34BinLoaderAggregate(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS bin_loaders (
			id              BIGSERIAL PRIMARY KEY,
			name            TEXT        NOT NULL,
			core_node_name  TEXT        NOT NULL,
			role            TEXT        NOT NULL CHECK (role IN ('produce','consume')),
			layout          TEXT        NOT NULL CHECK (layout IN ('shared_window','dedicated_positions')),
			replenishment   TEXT        NOT NULL CHECK (replenishment IN ('auto','operator')),
			outbound_dest   TEXT        NOT NULL DEFAULT '',
			inbound_source  TEXT        NOT NULL DEFAULT '',
			buffer_dest     TEXT        NOT NULL DEFAULT '',
			-- Whether a changeover commandeers this loader's card: "load THIS
			-- carrier, these cells are waiting for it". A property of the
			-- station, not of a style — see v98.
			changeover_load_directive BOOLEAN NOT NULL DEFAULT FALSE,
			config_gen      BIGINT      NOT NULL DEFAULT 1,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (core_node_name, role)
		)`,
		// dedicated_positions layout: one payload per physical position. The
		// global UNIQUE(position_node_id) is the load-bearing invariant.
		`CREATE TABLE IF NOT EXISTS bin_loader_homes (
			loader_id        BIGINT  NOT NULL REFERENCES bin_loaders(id) ON DELETE CASCADE,
			position_node_id BIGINT  NOT NULL REFERENCES nodes(id),
			payload_code     TEXT    NOT NULL,
			min_stock        INTEGER NOT NULL DEFAULT 0,
			uop_threshold    INTEGER NOT NULL DEFAULT 0,
			UNIQUE (position_node_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_bin_loader_homes_loader ON bin_loader_homes (loader_id)`,
		// shared_window layout: the allowed payload set on a single window.
		`CREATE TABLE IF NOT EXISTS bin_loader_payloads (
			loader_id     BIGINT  NOT NULL REFERENCES bin_loaders(id) ON DELETE CASCADE,
			payload_code  TEXT    NOT NULL,
			min_stock     INTEGER NOT NULL DEFAULT 0,
			uop_threshold INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (loader_id, payload_code)
		)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v34 bin-loader aggregate: %w", err)
		}
	}
	return nil
}

// v35LoaderHomeSortOrder adds the per-position ordering column used by the
// Nodes-page grid-drag loader editor. Additive + idempotent.
func v35LoaderHomeSortOrder(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loader_homes ADD COLUMN IF NOT EXISTS sort_order INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("v35 loader home sort_order: %w", err)
	}
	return nil
}

// v36LoaderArchivedAt adds the soft-delete marker for loaders (step 7). NULL = active;
// DeleteLoader sets NOW() instead of cascading away the loader + its analytics history.
// Additive + idempotent.
func v36LoaderArchivedAt(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS archived_at TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("v36 loader archived_at: %w", err)
	}
	return nil
}

// v37BinUOPAuditLoaderID adds the resolved loader surrogate to the inventory event log.
// PLAIN BIGINT (NO REFERENCES / NO cascade) stamped at event time so the historical
// attribution survives a node reassignment or a loader archive/delete. Partial index
// on (loader_id, applied_at) for the per-loader analytics rollup. Additive + idempotent.
func v37BinUOPAuditLoaderID(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE bin_uop_audit ADD COLUMN IF NOT EXISTS loader_id BIGINT`,
		`CREATE INDEX IF NOT EXISTS idx_bin_uop_audit_loader ON bin_uop_audit (loader_id, applied_at) WHERE loader_id IS NOT NULL`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(ledgerSQL(tx, s)); err != nil {
			return fmt.Errorf("v37 bin_uop_audit loader_id: %w", err)
		}
	}
	return nil
}

// v38DemandRegistryLoaderID adds the loader-identity column to demand_registry (the
// step-4 cutover). NULL for legacy ClaimSync rows; set from the aggregate when the
// registry is re-derived. The threshold monitor mints the loader_key from it. Additive
// + idempotent.
func v38DemandRegistryLoaderID(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE demand_registry ADD COLUMN IF NOT EXISTS loader_id BIGINT`); err != nil {
		return fmt.Errorf("v38 demand_registry loader_id: %w", err)
	}
	return nil
}

// v39DropLoaderCoreNodeName drops the loader's borrowed universal node id and its
// identity UNIQUE. After the identity cutover a loader is keyed by its surrogate id
// (the loader_key token on the wire) and resolves every delivery target through
// explicit member nodes, so core_node_name — synthetic for a multi-window loader —
// has no remaining job. DROP COLUMN cascades the UNIQUE(core_node_name, role). The
// per-position node ids in bin_loader_homes (REFERENCES nodes(id)) are untouched.
func v39DropLoaderCoreNodeName(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE bin_loaders DROP CONSTRAINT IF EXISTS bin_loaders_core_node_name_role_key`,
		`ALTER TABLE bin_loaders DROP COLUMN IF EXISTS core_node_name`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v39 drop bin_loaders.core_node_name: %w", err)
		}
	}
	return nil
}

// v40LoaderReplenishmentThreshold renames the replenishment enum value auto→threshold
// (role-aware) and swaps the CHECK constraint. Order matters: the old CHECK only allows
// ('auto','operator'), so an UPDATE to 'threshold' would violate it — drop the CHECK
// FIRST, convert, then add the new CHECK. Idempotent: after running there are no 'auto'
// rows and the new CHECK is in place; re-running is a no-op (no rows match, DROP/ADD IF).
func v40LoaderReplenishmentThreshold(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE bin_loaders DROP CONSTRAINT IF EXISTS bin_loaders_replenishment_check`,
		`UPDATE bin_loaders SET replenishment='threshold' WHERE replenishment='auto' AND role='produce'`,
		`UPDATE bin_loaders SET replenishment='operator'  WHERE replenishment='auto' AND role='consume'`,
		`ALTER TABLE bin_loaders ADD CONSTRAINT bin_loaders_replenishment_check CHECK (replenishment IN ('operator','threshold'))`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v40 replenishment auto→threshold: %w", err)
		}
	}
	return nil
}

// v40CheckAllowsThreshold is the v40 post-condition: the replenishment CHECK constraint
// now references 'threshold'. Reads the constraint def from the catalog.
func v40CheckAllowsThreshold(q schema.Querier) bool {
	var def string
	if err := q.QueryRow(`SELECT COALESCE(string_agg(pg_get_constraintdef(oid), ' '), '')
		FROM pg_constraint WHERE conrelid='bin_loaders'::regclass AND contype='c'`).Scan(&def); err != nil {
		return false
	}
	return strings.Contains(def, "threshold")
}

// v41LoaderHomeKind adds the home/buffer discriminator to bin_loader_homes so a
// dedicated loader's BUFFER slot (kept partials, no pinned payload) is no longer
// the same blank-payload row as an unpinned HOME position. Additive + idempotent;
// DEFAULT 'home' backfills every existing row as a home (no live buffer config
// exists yet). The CHECK pins the two-value domain.
func v41LoaderHomeKind(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE bin_loader_homes ADD COLUMN IF NOT EXISTS home_kind TEXT NOT NULL DEFAULT 'home'`,
		`ALTER TABLE bin_loader_homes DROP CONSTRAINT IF EXISTS bin_loader_homes_home_kind_check`,
		`ALTER TABLE bin_loader_homes ADD CONSTRAINT bin_loader_homes_home_kind_check CHECK (home_kind IN ('home','buffer'))`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v41 home_kind: %w", err)
		}
	}
	return nil
}

// v42Reservations creates the reservations table for the Phase-1
// reservation-sourcing seam. Dormant in Phase 0: no production code
// writes to it. store/reservations exposes the Acquire/Confirm/Release/Expire
// surface as stubs; Phase 1 fills the bodies and wires callers.
func v42Reservations(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS reservations (
		id          BIGSERIAL PRIMARY KEY,
		order_id    BIGINT NOT NULL REFERENCES orders(id),
		bin_id      BIGINT NOT NULL REFERENCES bins(id),
		state       TEXT NOT NULL DEFAULT 'pending',
		reserved_by TEXT NOT NULL DEFAULT '',
		reason      TEXT NOT NULL DEFAULT '',
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		expires_at  TIMESTAMPTZ NOT NULL
	)`); err != nil {
		return fmt.Errorf("create reservations table: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_reservations_order ON reservations(order_id)`); err != nil {
		return fmt.Errorf("create idx_reservations_order: %w", err)
	}
	_, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_reservations_bin ON reservations(bin_id)`)
	return err
}

// v43ReservationsBinActiveIndex adds the partial unique index that makes
// Phase-1 Acquire exactly-one-winner. Two concurrent Acquires on the same
// bin both try to INSERT a 'pending' row; only one can satisfy the uniqueness
// constraint and the other gets a conflict, returning the race signal.
// WHERE state IN ('pending','confirmed') leaves expired/released rows
// outside the constraint so a freed bin can be immediately re-reserved.
func v43ReservationsBinActiveIndex(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS uq_reservations_bin_active
		ON reservations (bin_id) WHERE state IN ('pending','confirmed')`)
	return err
}

// v44ReservationsSlotKind is the slot-reservation substrate: a resource_kind
// discriminator (bin|slot|mouth) + a nullable node_id target + per-kind partial
// unique indexes, so a slot reservation is a soft row keyed on node_id exactly as
// a bin reservation is keyed on bin_id. Additive and DORMANT — no code reads or
// writes slot/mouth rows yet (the bin path keeps working via resource_kind's 'bin'
// DEFAULT, which backfills every existing row). NO mouth index (the schema accepts
// a mouth row, but its granularity is the lane phase's call).
//
// It also folds the schema riders: a `state` domain CHECK (a typo previously
// ESCAPED the partial index silently), expires_at made nullable (retired as a
// reaping key — owner-liveness reaping keys on order liveness), and the
// always-” `reason` column dropped.
//
// NOTE ON THE PARTIAL-INDEX PREDICATES: `state IN ('pending','confirmed')` covers
// EVERY row today — release is a hard DELETE (reservations.Release/ReleaseBy*),
// never a state transition to a terminal value, so no released rows linger. The
// predicate is kept future-proof (and is now redundant-but-harmless alongside the
// state CHECK); do not read it as evidence that other states exist on disk.
func v44ReservationsSlotKind(tx *sql.Tx) error {
	stmts := []string{
		// Discriminator; DEFAULT 'bin' backfills existing rows to the bin kind.
		`ALTER TABLE reservations ADD COLUMN IF NOT EXISTS resource_kind TEXT NOT NULL DEFAULT 'bin'`,
		// Slot/mouth target; nullable (a bin row leaves it NULL). RESTRICT FK: a
		// reserved node cannot be admin-deleted out from under the hold (documented).
		`ALTER TABLE reservations ADD COLUMN IF NOT EXISTS node_id BIGINT REFERENCES nodes(id)`,
		// bin_id is no longer mandatory — slot/mouth rows carry node_id instead.
		`ALTER TABLE reservations ALTER COLUMN bin_id DROP NOT NULL`,
		// expires_at retired as a reaping key; nullable and no longer written.
		`ALTER TABLE reservations ALTER COLUMN expires_at DROP NOT NULL`,
		// reason was always '' — drop it.
		`ALTER TABLE reservations DROP COLUMN IF EXISTS reason`,
		// Kind domain.
		`ALTER TABLE reservations DROP CONSTRAINT IF EXISTS reservations_resource_kind_check`,
		`ALTER TABLE reservations ADD CONSTRAINT reservations_resource_kind_check CHECK (resource_kind IN ('bin','slot','mouth'))`,
		// Exactly-one-of the target columns, keyed by kind.
		`ALTER TABLE reservations DROP CONSTRAINT IF EXISTS reservations_kind_target_check`,
		`ALTER TABLE reservations ADD CONSTRAINT reservations_kind_target_check CHECK (
			(resource_kind = 'bin' AND bin_id IS NOT NULL AND node_id IS NULL)
			OR (resource_kind IN ('slot','mouth') AND node_id IS NOT NULL AND bin_id IS NULL))`,
		// State domain CHECK.
		`ALTER TABLE reservations DROP CONSTRAINT IF EXISTS reservations_state_check`,
		`ALTER TABLE reservations ADD CONSTRAINT reservations_state_check CHECK (state IN ('pending','confirmed'))`,
		// Rescope the bin active-uniqueness index to bin rows only.
		`DROP INDEX IF EXISTS uq_reservations_bin_active`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_reservations_bin_active
			ON reservations (bin_id) WHERE resource_kind='bin' AND state IN ('pending','confirmed')`,
		// Per-node active-uniqueness for slot rows — the slot dual of the bin index.
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_reservations_slot_active
			ON reservations (node_id) WHERE resource_kind='slot' AND state IN ('pending','confirmed')`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v44 reservations slot kind: %w", err)
		}
	}
	return nil
}

func migrateBinsCommandCenter(tx *sql.Tx) error {
	cols := []struct{ name, def string }{
		{"locked", "BOOLEAN NOT NULL DEFAULT false"},
		{"locked_by", "TEXT NOT NULL DEFAULT ''"},
		{"locked_at", "TIMESTAMPTZ"},
		{"last_counted_at", "TIMESTAMPTZ"},
		{"last_counted_by", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range cols {
		if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE bins ADD COLUMN IF NOT EXISTS %s %s`, c.name, c.def)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_bins_locked ON bins(locked) WHERE locked = true`); err != nil {
		return err
	}
	_, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_bins_label_unique ON bins(label) WHERE label != ''`)
	return err
}

func migrateNodeTypes(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE nodes ADD COLUMN IF NOT EXISTS node_type_id BIGINT`); err != nil {
		return fmt.Errorf("add node_type_id: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE nodes ADD COLUMN IF NOT EXISTS parent_id BIGINT REFERENCES nodes(id)`); err != nil {
		return fmt.Errorf("add parent_id: %w", err)
	}

	for _, rename := range [][2]string{
		{"SUP", "SMKT"}, {"LAN", "LANE"}, {"SHF", "SHUF"},
		{"CHG", "CHRG"}, {"OFL", "OVFL"}, {"STN", "STAG"},
		{"SMKT", "NGRP"},
	} {
		if _, err := tx.Exec(`UPDATE node_types SET code=$1 WHERE code=$2`, rename[1], rename[0]); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(`UPDATE nodes SET node_type_id = NULL WHERE node_type_id IN (SELECT id FROM node_types WHERE code = 'STG')`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM node_types WHERE code = 'STG'`); err != nil {
		return err
	}

	seeds := []struct{ code, name, desc string }{
		{"LANE", "Lane", "Lane (groups depth-ordered slots)"},
		{"NGRP", "Node Group", "Node group (synthetic parent for lanes and direct nodes)"},
	}
	for _, s := range seeds {
		if _, err := tx.Exec(`INSERT INTO node_types (code, name, description, is_synthetic) VALUES ($1, $2, $3, true) ON CONFLICT (code) DO NOTHING`,
			s.code, s.name, s.desc); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(`UPDATE nodes SET node_type_id = NULL WHERE node_type_id IN (SELECT id FROM node_types WHERE is_synthetic = false)`); err != nil {
		return err
	}

	var laneTypeID int64
	tx.QueryRow(`SELECT id FROM node_types WHERE code='LANE'`).Scan(&laneTypeID)
	if laneTypeID > 0 {
		if _, err := tx.Exec(`UPDATE nodes SET node_type_id = $1 WHERE node_type_id IN (SELECT id FROM node_types WHERE code = 'SHUF')`, laneTypeID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM node_types WHERE code = 'SHUF'`); err != nil {
		return err
	}

	return nil
}

// migrateShallowLanes inlines the legacy shallow-lane consolidation as
// raw SQL so it runs inside the v6 transaction. Pre-2026-05 it called
// methods on *DB which used the connection pool, escaping the
// migration's transactional scope.
func migrateShallowLanes(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT np.node_id FROM node_properties np JOIN nodes n ON n.id = np.node_id WHERE np.key = 'shallow' AND np.value = 'true'`)
	if err != nil {
		// node_properties may not exist on fresh DBs — treat as no-op.
		return nil
	}
	var shallowLaneIDs []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			shallowLaneIDs = append(shallowLaneIDs, id)
		}
	}
	rows.Close()

	for _, laneID := range shallowLaneIDs {
		var parentID sql.NullInt64
		if err := tx.QueryRow(`SELECT parent_id FROM nodes WHERE id=$1`, laneID).Scan(&parentID); err != nil {
			continue
		}
		if !parentID.Valid {
			continue
		}
		// Promote non-synthetic children to be direct children of the group.
		if _, err := tx.Exec(`UPDATE nodes SET parent_id=$1, updated_at=NOW()
			WHERE parent_id=$2 AND COALESCE(is_synthetic, false) = false`,
			parentID.Int64, laneID); err != nil {
			return err
		}
		// Clear the role property on those promoted children.
		if _, err := tx.Exec(`DELETE FROM node_properties
			WHERE key='role' AND node_id IN (
				SELECT id FROM nodes WHERE parent_id=$1
			)`, parentID.Int64); err != nil {
			return err
		}
		// Clean up the lane itself.
		if _, err := tx.Exec(`DELETE FROM node_properties WHERE node_id=$1`, laneID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM node_stations WHERE node_id=$1`, laneID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM node_payloads WHERE node_id=$1`, laneID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM nodes WHERE id=$1`, laneID); err != nil {
			return err
		}
	}
	return nil
}

// v8OrderPayloadCode adds payload_code column to orders for queued order fulfillment.
func v8OrderPayloadCode(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS payload_code TEXT NOT NULL DEFAULT ''`)
	return err
}

// v9OrderBins creates the order_bins junction table for multi-bin complex order tracking.
func v9OrderBins(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS order_bins (
		id          BIGSERIAL PRIMARY KEY,
		order_id    BIGINT NOT NULL REFERENCES orders(id),
		bin_id      BIGINT NOT NULL REFERENCES bins(id),
		step_index  INT NOT NULL,
		action      TEXT NOT NULL,
		node_name   TEXT NOT NULL,
		dest_node   TEXT NOT NULL DEFAULT '',
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		return fmt.Errorf("create order_bins table: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_order_bins_order ON order_bins(order_id)`); err != nil {
		return err
	}
	_, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_order_bins_bin ON order_bins(bin_id)`)
	return err
}

// v5MissionTelemetryBackfill creates summary rows for historical completed orders.
func v5MissionTelemetryBackfill(tx *sql.Tx) error {
	_, err := tx.Exec(`INSERT INTO mission_telemetry
		(order_id, vendor_order_id, robot_id, station_id, order_type,
		 source_node, delivery_node, terminal_state,
		 core_created, core_completed, duration_ms)
		SELECT o.id, o.vendor_order_id, o.robot_id, o.station_id, o.order_type,
			o.source_node, o.delivery_node, o.vendor_state,
			o.created_at, COALESCE(o.completed_at, o.updated_at),
			EXTRACT(EPOCH FROM (COALESCE(o.completed_at, o.updated_at) - o.created_at))::BIGINT * 1000
		FROM orders o
		WHERE o.status IN ('confirmed', 'delivered', 'failed', 'cancelled')
		AND o.vendor_order_id != ''
		AND NOT EXISTS (SELECT 1 FROM mission_telemetry mt WHERE mt.order_id = o.id)`)
	return err
}

// v10OrderWaitIndex adds wait_index column to orders.
func v10OrderWaitIndex(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS wait_index INTEGER NOT NULL DEFAULT 0`)
	return err
}

// v11FixPayloadBinTypesFK fixes payload_bin_types.payload_id foreign key.
func v11FixPayloadBinTypesFK(tx *sql.Tx) error {
	return fixPayloadFK(tx, "payload_bin_types", "payload_bin_types_payload_id_fkey")
}

// v12FixPayloadManifestFK fixes payload_manifest.payload_id foreign key.
func v12FixPayloadManifestFK(tx *sql.Tx) error {
	return fixPayloadFK(tx, "payload_manifest", "payload_manifest_payload_id_fkey")
}

// v13FixNodePayloadsFK fixes node_payloads.payload_id foreign key.
func v13FixNodePayloadsFK(tx *sql.Tx) error {
	return fixPayloadFK(tx, "node_payloads", "node_payloads_payload_id_fkey")
}

// v14OrderProcessNode adds the process_node column to orders. Distinct
// from source_node — process_node names the line node a swap order
// belongs to so ApplyComplexPlan can pick the line bin for
// order.BinID and the release-time fallback can locate the right bin.
//
// Uses ALTER TABLE ... ADD COLUMN IF NOT EXISTS so PostgreSQL itself
// enforces idempotency. Pre-2026-05 the migration did a Go-side
// schema.ColumnExists check then unconditional ALTER ADD COLUMN; if
// that check returned a stale answer (connection pool / search_path
// edge case), the migration silently no-op'd while the runner still
// recorded the version row. The plant ALN_001-class incident traced
// to this failure mode is what motivated both this DB-level
// idempotency and the transactional runner above.
func v14OrderProcessNode(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS process_node TEXT NOT NULL DEFAULT ''`)
	return err
}

// v16OrderQueueReason is Phase 4 of the bin-transit-state project.
func v16OrderQueueReason(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS queue_reason TEXT NOT NULL DEFAULT ''`)
	return err
}

// v48OrderQueueCodeCause adds the structured companions to orders.queue_reason.
// See the migration-list comment for v48. Both columns are nullable (NULL = a
// pre-schema row, or a cleared reason); no default, no backfill — existing rows
// keep NULL and read as "uncoded" until the next time the order is parked.
func v48OrderQueueCodeCause(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS queue_code TEXT`,
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS queue_cause TEXT`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v48 orders queue_code/queue_cause: %w", err)
		}
	}
	return nil
}

// v49PlantClaimsMirror creates the two Core mirror tables for the
// plant-claims feed (Edge → Core subject plant.claims). process_styles is one
// row per (process, style) Edge reports; style_claims is one row per
// sourceability-relevant claim under that (process, style). Both are owned by
// the feed: the handler DELETEs then re-INSERTs for a process on every
// message, so the tables are a pure mirror of Edge's plant spec at a point in
// time. config_gen lets the handler reject a stale (older) snapshot for a
// process when a newer one already landed.
//
// No foreign keys to Edge-owned entities: process_id/style_id are opaque
// Edge identifiers (names), mirrored verbatim. The dirty index the
// recompute consumes (payload_code → set of (process, style)) is derived in
// code from style_claims, not stored as a table.
func v49PlantClaimsMirror(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS process_styles (
			process_id   TEXT NOT NULL,
			style_id     TEXT NOT NULL,
			config_gen   BIGINT NOT NULL DEFAULT 0,
			updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (process_id, style_id)
		)`,
		`CREATE TABLE IF NOT EXISTS style_claims (
			process_id          TEXT NOT NULL,
			style_id            TEXT NOT NULL,
			core_node_name      TEXT NOT NULL,
			role                TEXT NOT NULL,
			swap_mode           TEXT NOT NULL,
			payload_code        TEXT NOT NULL DEFAULT '',
			allowed_payload_codes TEXT NOT NULL DEFAULT '[]',
			uop_capacity        INTEGER NOT NULL DEFAULT 0,
			reorder_point       INTEGER NOT NULL DEFAULT 0,
			seq                 INTEGER NOT NULL DEFAULT 0
		)`,
		// Dirty-index lookup: which (process, style) rows need recompute when a
		// payload changes. The primary payload is indexed; the allowed set is a
		// JSON array the handler scans in code for the secondary matches.
		`CREATE INDEX IF NOT EXISTS idx_style_claims_payload
			ON style_claims (payload_code)`,
		`CREATE INDEX IF NOT EXISTS idx_style_claims_process_style
			ON style_claims (process_id, style_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v49 plant-claims mirror: %w", err)
		}
	}
	return nil
}

// v50AdvancedLoadSequence adds the advanced load sequence surface. Two parts:
//
//  1. payloads.advanced_load_sequence — a nullable NAME field. Empty/NULL =
//     today's single load block (byte-identical, no behavior change). A name
//     set selects a configured binTask-name sequence from load_sequences; the
//     dispatch path expands the load leg into one same-location block per name.
//
//  2. load_sequences — the editable registry: one row per sequence name, with
//     task_names a JSON array of binTask names in execution order. Data, not
//     constants — a plant names its RDS-side binTask keys differently, so the
//     list lives in a table an engineer edits, not in code. Seeded with the one
//     sequence the quarter-child-cart feature needs (Child cart interlock → the
//     four-name order from the working Postman order in the evidence doc).
//
// The seed is INSERT ... ON CONFLICT DO NOTHING so re-running is a no-op and an
// engineer's edits to the seeded row are never clobbered.
func v50AdvancedLoadSequence(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE payloads ADD COLUMN IF NOT EXISTS advanced_load_sequence TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS load_sequences (
			name        TEXT PRIMARY KEY,
			task_names  TEXT NOT NULL DEFAULT '[]',
			updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		// Seed the one sequence the feature ships with. task_names is a JSON
		// array in execution order; the plant may rename any key, so the seeded
		// values are a starting point, not authoritative.
		`INSERT INTO load_sequences (name, task_names) VALUES
			('Child cart interlock', '["Go_AP1","Spin_90","load","Spin_inverse_90"]')
		 ON CONFLICT (name) DO NOTHING`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v50 advanced load sequence: %w", err)
		}
	}
	return nil
}

// v51ProcessStyleActive marks which mirrored style a process is running.
//
// Core had no notion of a running style at all: the plant-claims feed carried a
// process's styles and their claims but no active flag, so the sourcing page
// could only say what a process COULD change over to, never what it is on now.
// Edge has known all along — processes.active_style_id, the same field Edge
// resolves node claims through — it simply never crossed the wire.
//
// Additive and idempotent: NOT NULL DEFAULT FALSE, so every existing row reads
// "not the active style" until the next plant-claims snapshot lands (Edge
// republishes on every spec change, on a timer, and at boot, so that is minutes
// at worst). A partial index rather than a UNIQUE constraint: at most one style
// per process should be active, but a mid-flight snapshot is replaced
// wholesale inside one transaction, and a hard constraint would turn a
// transient double-active during replace into a failed mirror write.
func v51ProcessStyleActive(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE process_styles ADD COLUMN IF NOT EXISTS is_active BOOLEAN NOT NULL DEFAULT FALSE`,
		`CREATE INDEX IF NOT EXISTS ix_process_styles_active
			ON process_styles (process_id) WHERE is_active`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v51 process_styles.is_active: %w", err)
		}
	}
	return nil
}

// v69ReservationsMouthMode adds the lane-mouth substrate to reservations: a
// nullable mode discriminator (carried only by mouth rows) and a plain read
// index. Additive and DORMANT — no production code writes mouth rows yet.
//
// The v44 substrate already did most of the work: 'mouth' is a legal
// resource_kind, node_id is a nullable target, and there is deliberately NO
// unique index on mouth rows — so several active mouth rows per lane (mode
// sharing) is already schema-legal. This migration only supplies the two things
// that were still missing:
//
//   - mode: inbound | outbound | dig, nullable. A bin or slot row never sets it
//     (leaves it NULL); a mouth row always carries one. The CHECK pins the domain
//     without coupling to resource_kind, so a NULL-mode bin/slot row passes and a
//     mouth row with an out-of-domain mode fails.
//   - idx_reservations_kind_node: a PLAIN (non-unique) index on
//     (resource_kind, node_id) for the per-lane "active mouth rows" read the
//     admission rule runs. Non-unique by design — mode sharing needs multiple
//     active mouth rows on one lane node.
func v69ReservationsMouthMode(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE reservations ADD COLUMN IF NOT EXISTS mode TEXT`,
		`ALTER TABLE reservations DROP CONSTRAINT IF EXISTS reservations_mode_check`,
		`ALTER TABLE reservations ADD CONSTRAINT reservations_mode_check CHECK (mode IS NULL OR mode IN ('inbound','outbound','dig'))`,
		`CREATE INDEX IF NOT EXISTS idx_reservations_kind_node ON reservations (resource_kind, node_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v69 reservations mouth mode: %w", err)
		}
	}
	return nil
}

// v52EdgeLinesideReports creates edge_lineside_reports: the Edge's periodic
// per-consuming-node lineside on-hand. One row per
// (station, core_node_name, payload_code), upserted on each 60s report. It was
// built as a shadow read-model, decided replenishment from 2026-07-24, and since
// the 2026-09-23 seat-count ruling is a checksum: Core compares each report
// against its replica on ingest (v127 adds the carrier columns) and decides
// nothing from it. Its OWN table — NOT bins — and nothing here writes
// bins.uop_remaining. (An earlier version of this comment added "the delta
// path stays that column's only writer" — that was never true: the delta
// apply at uop/applier.go is one writer among several; manifest writes
// (service/bin_manifest.go), counts (store/bins.RecordCount) and the
// release-claim sync all write the column too. The claim this paragraph
// actually needs is the narrow one: this MIGRATION writes no bin rows.)
func v52EdgeLinesideReports(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS edge_lineside_reports (
		station         TEXT NOT NULL,
		core_node_name  TEXT NOT NULL,
		payload_code    TEXT NOT NULL,
		bin_count       INTEGER NOT NULL DEFAULT 0,
		bin_uop         INTEGER NOT NULL DEFAULT 0,
		bucket_qty      INTEGER NOT NULL DEFAULT 0,
		reported_at     TIMESTAMPTZ NOT NULL,
		updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (station, core_node_name, payload_code)
	)`); err != nil {
		return fmt.Errorf("v52 edge_lineside_reports: %w", err)
	}
	return nil
}

// v70DropPendingRestocks retires the restore-blockers subsystem's table. The
// subsystem is deleted (blockers lie), so the table is dead storage on every
// environment. DROP IF EXISTS is a no-op on a DB that never had it. See v23's
// verify note: it is deliberately always-true so this drop is never undone by
// the self-heal.
//
// Carried the number 52 on refactor-phase1; renumbered to 70 at transplant
// (2026-07-30) — main had taken 52 for edge_lineside_reports and run on to 68.
func v70DropPendingRestocks(tx *sql.Tx) error {
	_, err := tx.Exec(`DROP TABLE IF EXISTS pending_restocks`)
	return err
}

// v23PendingRestocks creates the crash-safe restore-listener registry.
// The in-memory restoreRegistry would lose its entries on Core
// restart, leaving toggle-on blockers stranded in shuffle slots. The
// table is consulted at registration time, fire time, parent-
// terminal time, and at boot (re-register listeners against still-
// valid complex parents; delete stale rows).
//
// synthetic_parent_id is the OrderTypeReshuffleRestore parent row
// pre-created at scheduling time (we still create it up-front so the
// fire-time work is just "wrap the persisted plan as compound
// children of an existing parent").
func v23PendingRestocks(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS pending_restocks (
		id                    BIGSERIAL PRIMARY KEY,
		complex_parent_id     BIGINT NOT NULL,
		synthetic_parent_id   BIGINT NOT NULL,
		target_bin_id         BIGINT NOT NULL,
		expected_from_node_id BIGINT NOT NULL,
		restock_plan_json     TEXT NOT NULL,
		created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (complex_parent_id)
	)`)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`CREATE INDEX IF NOT EXISTS pending_restocks_target_bin_idx ON pending_restocks (target_bin_id)`)
	return err
}

// v24PendingLaneExtensions creates the persistence table for the
// lane-lock-extension listener (post-v7 cleanup). Same shape as
// pending_restocks but tighter — the lane-hold listener doesn't need
// a synthetic parent or a JSON-encoded plan; just lane ID, target
// bin ID, and the expected from-node for the race-guard at fire time.
//
// One row per active lane-hold listener; deleted on listener fire
// (bin transit), parent cancel, parent fail, and stale-row sweep at
// boot.
func v24PendingLaneExtensions(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS pending_lane_extensions (
		id                    BIGSERIAL PRIMARY KEY,
		complex_parent_id     BIGINT NOT NULL,
		lane_id               BIGINT NOT NULL,
		target_bin_id         BIGINT NOT NULL,
		expected_from_node_id BIGINT NOT NULL,
		created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (complex_parent_id)
	)`)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`CREATE INDEX IF NOT EXISTS pending_lane_extensions_target_bin_idx ON pending_lane_extensions (target_bin_id)`)
	return err
}

// v17UOPBinAsTruth is the consolidated migration for the UOP bin-as-
// truth refactor. The pre-production rollout cycled through six staged
// migrations (v17a-v23 in early drafts of this file) — shadow column,
// shadow table, dedup, per-station flag, then drops — that were never
// run against a production DB. Collapsed here into the final-shape
// schema so fresh installs and dev rebuilds get a clean line.
//
// Three additions:
//
//   - bin_uop_audit table. Append-only forensic log for every write
//     to bins.uop_remaining via BinManifestService and every operator
//     override / delta apply. Includes the metadata jsonb column for
//     override-row context (disposition kind, per-part diff).
//   - lineside_buckets table. Core mirror of the Edge bucket model;
//     composite UNIQUE on (station, node_id, pair_key, style_id,
//     part_number); CHECK (qty >= 0) — empty buckets are deleted
//     (Option C: location-only, active/inactive computed at query).
//   - inventory_delta_dedup table. Per-(station, scope_kind, scope_key)
//     last_seq high-water mark for at-most-once delta application.
//     Distinct from inbox_dedup (which gates order-message processing).
func v17UOPBinAsTruth(tx *sql.Tx) error {
	if _, err := tx.Exec(ledgerSQL(tx, `CREATE TABLE IF NOT EXISTS bin_uop_audit (
		id           BIGSERIAL PRIMARY KEY,
		bin_id       BIGINT NOT NULL,
		before_uop   INTEGER,
		after_uop    INTEGER NOT NULL,
		op           TEXT NOT NULL,
		source       TEXT NOT NULL DEFAULT '',
		order_id     BIGINT,
		payload_code TEXT NOT NULL DEFAULT '',
		actor        TEXT NOT NULL DEFAULT '',
		metadata     JSONB,
		applied_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)); err != nil {
		return fmt.Errorf("create bin_uop_audit: %w", err)
	}
	if _, err := tx.Exec(ledgerSQL(tx, `CREATE INDEX IF NOT EXISTS idx_bin_uop_audit_bin_time ON bin_uop_audit(bin_id, applied_at DESC)`)); err != nil {
		return fmt.Errorf("index bin_uop_audit(bin_id, applied_at): %w", err)
	}
	if _, err := tx.Exec(ledgerSQL(tx, `CREATE INDEX IF NOT EXISTS idx_bin_uop_audit_op ON bin_uop_audit(op)`)); err != nil {
		return fmt.Errorf("index bin_uop_audit(op): %w", err)
	}

	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS lineside_buckets (
		id BIGSERIAL PRIMARY KEY,
		station TEXT NOT NULL,
		node_id BIGINT NOT NULL,
		pair_key TEXT NOT NULL,
		style_id BIGINT NOT NULL,
		part_number TEXT NOT NULL,
		qty INTEGER NOT NULL CHECK (qty >= 0),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE (station, node_id, pair_key, style_id, part_number)
	)`); err != nil {
		return fmt.Errorf("create lineside_buckets: %w", err)
	}
	// Round-3 Obs 8 (v21) replaces node_id with core_node_name on this
	// table. On a fresh DB, schema.Apply ran the new shape before the
	// migration pipeline started, so this index target won't exist —
	// only create the index when the legacy column is present. The
	// new-shape equivalent index gets created by v21.
	if _, err := tx.Exec(`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'lineside_buckets' AND column_name = 'node_id'
			) THEN
				CREATE INDEX IF NOT EXISTS idx_lineside_buckets_node_style ON lineside_buckets(node_id, style_id);
			END IF;
		END $$`); err != nil {
		return fmt.Errorf("index lineside_buckets(node_id, style_id): %w", err)
	}

	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS inventory_delta_dedup (
		station TEXT NOT NULL,
		scope_kind TEXT NOT NULL,
		scope_key TEXT NOT NULL,
		last_seq BIGINT NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (station, scope_kind, scope_key)
	)`); err != nil {
		return fmt.Errorf("create inventory_delta_dedup: %w", err)
	}
	return nil
}

// v15BinTransitState is Phase 1 of the bin-transit-state project. Two
// changes that together let bins move into a logical "in flight" state
// the moment a robot picks them up, freeing their source slot:
//
//  1. A single global synthetic node `_TRANSIT` (is_synthetic=true) that
//     bins occupy while the fleet is carrying them.
//
//  2. `bins.anomaly_at` timestamp column, stamped when an order fails or
//     cancels while one of its bins is still at `_TRANSIT`.
func v15BinTransitState(tx *sql.Tx) error {
	// Idempotent: if a node named `_TRANSIT` already exists with the
	// correct flag, leave it alone. If it exists with the WRONG flag,
	// fail loudly — silently accepting a hand-seeded
	// `is_synthetic=false` row would let the transit-state code
	// believe a synthetic node exists when the rest of the system
	// (lane queries, occupancy reports) treats it as a real node.
	var (
		transitID   int64
		isSynthetic bool
	)
	row := tx.QueryRow(`SELECT id, is_synthetic FROM nodes WHERE name = '_TRANSIT'`)
	if err := row.Scan(&transitID, &isSynthetic); err == nil {
		if !isSynthetic {
			return fmt.Errorf("v15 migration: _TRANSIT node id=%d exists with is_synthetic=false; "+
				"refuse to proceed (manually fix: UPDATE nodes SET is_synthetic=true WHERE id=%d)",
				transitID, transitID)
		}
	} else {
		if _, err := tx.Exec(`INSERT INTO nodes (name, is_synthetic, enabled) VALUES ('_TRANSIT', true, true)`); err != nil {
			return fmt.Errorf("create _TRANSIT node: %w", err)
		}
	}

	if _, err := tx.Exec(`ALTER TABLE bins ADD COLUMN IF NOT EXISTS anomaly_at TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("add bins.anomaly_at: %w", err)
	}
	return nil
}

// fixPayloadFK checks if a payload_id FK already references payloads (no-op on fresh DBs)
// and recreates it if it still points to the old blueprints table.
func fixPayloadFK(tx *sql.Tx, table, constraintName string) error {
	var refTable string
	tx.QueryRow(`
		SELECT cc.table_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.referential_constraints rc ON rc.constraint_name = tc.constraint_name
		JOIN information_schema.constraint_column_usage cc ON cc.constraint_name = rc.unique_constraint_name
		WHERE tc.constraint_name = $1
	`, constraintName).Scan(&refTable)
	if refTable == "payloads" {
		return nil
	}
	if _, err := tx.Exec(`ALTER TABLE ` + table + ` DROP CONSTRAINT IF EXISTS ` + constraintName); err != nil {
		return err
	}
	_, err := tx.Exec(`ALTER TABLE ` + table + ` ADD CONSTRAINT ` + constraintName +
		` FOREIGN KEY (payload_id) REFERENCES payloads(id) ON DELETE CASCADE`)
	return err
}

// v53BackfillTelemetryRobotID repairs summary rows written with a blank
// robot_id.
//
// finalizeMissionTelemetry took the robot from the status-change event
// rather than from the order it had already loaded, and terminal
// transitions frequently carry no robot on the event. Every affected row
// is invisible to the per-robot breakdown and to the robot filter, so the
// history stays broken even after the writer is fixed unless it is
// backfilled. orders.robot_id is the authoritative value the writer should
// have used, so copy it across.
//
// Deliberately not verify-gated: the post-condition ("no blank robot_id")
// is legitimately unreachable for orders that genuinely never had a robot
// assigned, so a verify would re-run this forever.
func v53BackfillTelemetryRobotID(tx *sql.Tx) error {
	_, err := tx.Exec(`UPDATE mission_telemetry mt
		SET robot_id = o.robot_id
		FROM orders o
		WHERE mt.order_id = o.id
		  AND mt.robot_id = ''
		  AND o.robot_id <> ''`)
	return err
}

// v54BackfillMissionEventRobotID is the other half of 53.
//
// 53 repaired mission_telemetry and the summary writer. The per-transition
// writer immediately above it in the same file — recordMissionEvent — kept
// taking the robot from the EVENT, so mission_events.robot_id stayed blank on
// every transition where the vendor carried no vehicle. That is all sim
// DriveState calls and most terminal transitions, which is most of the table.
//
// The blank id is not the only casualty: recordMissionEvent gates its robot
// position snapshot on the same value, so those rows also have NULL
// robot_x/y/angle/battery/station. Those cannot be backfilled — the position
// was a point-in-time cache read and is gone. This recovers the identity,
// which is what the per-robot breakdown and the robot filter need.
//
// Not verify-gated, same reasoning as 53: "no blank robot_id" is legitimately
// unreachable for orders that never had a robot, so a verify would re-run
// this forever.
// v57RenameDowntimePartitions renames downtime_events_y2026m07 to
// downtime_events_2026_07, aligning with store/heartbeat's cell_part_events
// form.
//
// This is not cosmetic. createMonthPartition now emits the aligned name, and
// CREATE TABLE IF NOT EXISTS guards the NAME, not the RANGE — so on any
// database carrying legacy-named partitions the new one fails with
//
//	partition "downtime_events_2026_07" would overlap partition
//	"downtime_events_y2026m07" (SQLSTATE 42P17)
//
// and the month has no usable partition. Caught on the houseserver sim,
// 2026-07-25, which is the only place downtime_events has ever had rows.
//
// A rename is metadata-only: no data moves, no locks beyond the catalog
// update, and the partition keeps its bounds and its attachment.
func v57RenameDowntimePartitions(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT c.relname
		FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_class p ON p.oid = i.inhparent
		WHERE p.relname = 'downtime_events'
		  AND c.relname ~ '^downtime_events_y[0-9]{4}m[0-9]{2}$'`)
	if err != nil {
		return fmt.Errorf("v57 list legacy partitions: %w", err)
	}
	var legacy []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return fmt.Errorf("v57 scan partition name: %w", err)
		}
		legacy = append(legacy, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("v57 iterate partitions: %w", err)
	}

	for _, old := range legacy {
		// downtime_events_yYYYYmMM -> downtime_events_YYYY_MM
		year := old[len("downtime_events_y") : len("downtime_events_y")+4]
		month := old[len(old)-2:]
		renamed := fmt.Sprintf("downtime_events_%s_%s", year, month)
		if _, err := tx.Exec(fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`, old, renamed)); err != nil {
			return fmt.Errorf("v57 rename %s -> %s: %w", old, renamed, err)
		}
	}
	return nil
}

// v56SourceabilityEvents persists the verdict changes SourceabilityMonitor
// already computes and throws away every two minutes.
//
// The monitor recomputes per-(process, style) sourceability, already runs the
// edge-triggered diff (wireChanged), broadcasts the result to Edge — and
// stores nothing. The 2026-07-21 incident's root physical condition was zero
// system stock on SYN-PART07A.06. ShinGo knew, continuously, and did not write
// it down.
//
// Column vocabulary follows bin_uop_audit (op / source / actor / metadata)
// rather than inventing a new one — that table is the newest and best-designed
// shape in this schema and new tables converge on it.
//
// Write volume is near zero in steady state: edge-triggered on an
// operator-visible verdict change, so dozens of verdicts per cycle produce
// rows only when one actually moves.
func v56SourceabilityEvents(tx *sql.Tx) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS sourceability_events (
			id              BIGSERIAL PRIMARY KEY,
			process_key     TEXT NOT NULL,
			style_id        TEXT NOT NULL DEFAULT '',
			payload_code    TEXT NOT NULL DEFAULT '',
			sourceable      BOOLEAN NOT NULL,
			status          TEXT NOT NULL DEFAULT '',
			reason          TEXT NOT NULL DEFAULT '',
			missing_payload TEXT NOT NULL DEFAULT '',
			op              TEXT NOT NULL DEFAULT 'sourceability_change',
			source          TEXT NOT NULL DEFAULT '',
			actor           TEXT NOT NULL DEFAULT 'system',
			metadata        JSONB,
			observed_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		// "when did this process last change verdict" and "what happened to
		// this payload" are the two questions; both are covered.
		`CREATE INDEX IF NOT EXISTS idx_sourceability_events_key_time
			ON sourceability_events(process_key, style_id, observed_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_sourceability_events_payload_time
			ON sourceability_events(missing_payload, observed_at DESC)
			WHERE missing_payload <> ''`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("v56 %q: %w", stmt, err)
		}
	}
	return nil
}

// v55OrderHistoryReasonColumns adds the typed reason to the history row.
//
// order_history is the oldest and most load-bearing table in the schema and
// has been (order_id, status, detail, created_at) with one index the whole
// time. `detail` is prose, so every consumer that wanted a category had to
// substring-match it — the bug class that once classified 100% of failures as
// "Robot blocked" by finding a word in a sentence.
//
//	code   protocol.TermCode on a terminal row, protocol.QueueCode on a
//	       →queued row. Both are typed, exhaustiveness-tested vocabularies.
//	actor  who caused it. Already set at every Fail/Skip call site and
//	       dropped on the floor by transition().
//	ref    what the reason CONCERNS — the VDA 5050 errorReferences idea.
//	       JSONB so `ref->>'payload'` is a GROUP BY rather than a LIKE.
//
// queue_code on the →queued row is the other half. orders.queue_code is a LIVE
// column overwritten in place, so it only ever answers "what is stuck right
// now" — which is the single reason starvation-by-cause has been unqueryable.
//
// Additive and nullable. No backfill: rows written before this have no code,
// and inferring one from `detail` would rebuild the substring matching this
// replaces. Uncoded is the honest value.
func v55OrderHistoryReasonColumns(tx *sql.Tx) error {
	for _, stmt := range []string{
		`ALTER TABLE order_history ADD COLUMN IF NOT EXISTS code TEXT`,
		`ALTER TABLE order_history ADD COLUMN IF NOT EXISTS actor TEXT`,
		`ALTER TABLE order_history ADD COLUMN IF NOT EXISTS ref JSONB`,
		// Purpose-built, matching bin_uop_audit's shape: the questions are
		// "what happened for this reason" and "what happened to this payload".
		// Partial — the columns are NULL on every pre-migration row and on
		// every uncoded transition, which is most of them.
		`CREATE INDEX IF NOT EXISTS idx_order_history_code
			ON order_history(code, created_at) WHERE code IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_order_history_ref_payload
			ON order_history((ref->>'payload')) WHERE ref IS NOT NULL`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("v55 %q: %w", stmt, err)
		}
	}
	return nil
}

func v54BackfillMissionEventRobotID(tx *sql.Tx) error {
	_, err := tx.Exec(`UPDATE mission_events me
		SET robot_id = o.robot_id
		FROM orders o
		WHERE me.order_id = o.id
		  AND me.robot_id = ''
		  AND o.robot_id <> ''`)
	return err
}

// v58DropLinesideCoreNodeNameDefault removes the DEFAULT ” that v21 had to
// put on lineside_buckets.core_node_name to add the column to a populated
// table, and that a fresh install has never had.
//
// Dropping a default does not touch existing rows — it only stops future
// inserts from silently filling in the UNKNOWN value for a column that is part
// of the table's uniqueness. Every insert site names the column explicitly, so
// nothing loses a value it was relying on.
//
// THIS IS THE FORWARD HALF ONLY, and the data half is deliberately not here.
// If a plant already carries lineside_buckets rows with core_node_name = ”,
// they are still there and still inside
// UNIQUE (station, core_node_name, pair_key, style_id, part_number) — where
// unrelated nodes' buckets would have collided into one row. A blind DELETE or
// backfill from this migration would be guessing at data it cannot see.
//
// So it is a question for the plant-dump rehearsal (B1/O5), one query:
//
//	SELECT count(*) FROM lineside_buckets WHERE core_node_name = '';
//
// If that is zero at every plant, say so HERE and the question is closed
// forever. If it is not, the cleanup is its own migration written against
// what the rows actually turn out to be.
func v58DropLinesideCoreNodeNameDefault(tx *sql.Tx) error {
	if !schema.ColumnExists(tx, "lineside_buckets", "core_node_name") {
		return nil
	}
	if _, err := tx.Exec(`ALTER TABLE lineside_buckets ALTER COLUMN core_node_name DROP DEFAULT`); err != nil {
		return fmt.Errorf("drop lineside_buckets.core_node_name default: %w", err)
	}
	return nil
}

// v59DemandOrigins creates the demand grain: one row per continuous period
// during which a place needed material, plus the link from each order back to
// the demand it served.
//
// THIS IS THE TABLE'S ONLY HOME. It is deliberately NOT in postgres_ddl.go,
// and that is not a style preference.
//
// schema.Apply runs the baseline DDL before the versioned migrations, on both
// fresh and aged databases. So a CREATE TABLE IF NOT EXISTS in the baseline
// always wins and the migration's copy never runs anywhere — two copies of
// one DDL with only one live, and no test able to tell you they disagree,
// because both convergence paths would be sourcing the table from the
// baseline. That was verified the expensive way: a deliberate DEFAULT
// divergence between the two copies passed TestSchemaConvergesAcrossVintages.
//
// Single-homed here, both convergence paths run THIS code, so a divergence
// has somewhere to show up. sourceability_events (v56) is the precedent.
//
// The orders ALTERs below are a different case and correctly live in three
// places — see the comment on them.
func v59DemandOrigins(tx *sql.Tx) error {
	if _, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS demand_origins (
		    origin_id         UUID PRIMARY KEY,
		    episode_key       TEXT NOT NULL,
		    kind              TEXT NOT NULL,
		    direction         TEXT NOT NULL DEFAULT '',
		    trigger_kind      TEXT NOT NULL DEFAULT '',
		    trigger_ref       TEXT NOT NULL DEFAULT '',
		    parent_origin_id  UUID,
		    station_id        TEXT NOT NULL DEFAULT '',
		    process_id        BIGINT NOT NULL DEFAULT 0,
		    core_node_name    TEXT NOT NULL DEFAULT '',
		    payload_code      TEXT NOT NULL DEFAULT '',
		    opened_at         TIMESTAMPTZ NOT NULL,
		    opened_total      INTEGER NOT NULL DEFAULT 0,
		    threshold         INTEGER NOT NULL DEFAULT 0,
		    used_edge_reports BOOLEAN NOT NULL DEFAULT false,
		    revision          BIGINT NOT NULL DEFAULT 1,
		    expected_orders   INTEGER,
		    expected_reason   TEXT NOT NULL DEFAULT '',
		    uop_delivered     INTEGER NOT NULL DEFAULT 0,
		    rerequest_count   INTEGER NOT NULL DEFAULT 0,
		    signal_count      INTEGER NOT NULL DEFAULT 0,
		    discretionary     BOOLEAN NOT NULL DEFAULT false,
		    closed_at         TIMESTAMPTZ,
		    close_reason      TEXT NOT NULL DEFAULT ''
		)`); err != nil {
		return fmt.Errorf("create demand_origins: %w", err)
	}
	if _, err := tx.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_demand_origins_open_key
		    ON demand_origins(episode_key) WHERE closed_at IS NULL`); err != nil {
		return fmt.Errorf("create demand_origins open-key index: %w", err)
	}
	if _, err := tx.Exec(`
		CREATE INDEX IF NOT EXISTS idx_demand_origins_opened_at
		    ON demand_origins(opened_at)`); err != nil {
		return fmt.Errorf("create demand_origins opened_at index: %w", err)
	}
	// Idempotent, and deliberately duplicating migrateAddBaselineColumns:
	// that runs pre-baseline on every startup to keep an aged DB bootable,
	// this is the versioned record of when the columns became required. Same
	// pairing queue_code/queue_cause already use.
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS origin_id UUID`); err != nil {
		return fmt.Errorf("add orders.origin_id: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS origin_class TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add orders.origin_class: %w", err)
	}
	// idx_orders_origin_id is NOT created here. Every other idx_orders_* lives
	// in postgres_ddl.go, which runs ahead of this and would win — the same
	// only-one-copy-runs trap as the table above, so the index keeps its home
	// with its siblings and this migration does not carry a second copy.
	return nil
}

// v60DemandOriginClosedBy records which mechanism ended an episode:
// "notification" (a close path fired) or "sweep" (the reconciler noticed).
//
// NO DEFAULT, DELIBERATELY. NULL means "the sender did not say" — an older Edge,
// or a row written before this column existed — and that is a different fact
// from "the notification path closed it". Defaulting to 'notification' would
// make those two indistinguishable and would report the notification paths as
// carrying work they may never have done. That is the lying-default pattern
// this branch has now hit six times: absence of data rendering as presence of a
// finding.
func v60DemandOriginClosedBy(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`ALTER TABLE demand_origins ADD COLUMN IF NOT EXISTS closed_by TEXT`); err != nil {
		return fmt.Errorf("add demand_origins.closed_by: %w", err)
	}
	return nil
}

// v61OrphanAgedAt moves orphan aging off origin_class and onto its own
// nullable timestamp.
//
// SINGLE-HOMED HERE, NOT IN THE BASELINE. postgres_ddl.go runs ahead of the
// versioned migrations on every startup, fresh and aged alike, so a column
// declared in both places has one live copy and one dead one and no test can
// report which is which — the trap B9 was written for.
//
// orders.origin_id/origin_class are the one exception on this table and they
// earn it: the BASELINE declares idx_orders_origin_id, an index that runs
// inside schema.Apply ahead of this whole pipeline, so an aged plant DB needs
// the column present before then or startup dies on "column does not exist".
// NOTHING INDEXES orphan_aged_at, so it has no such claim and gets one home.
// Convergence still holds because an ALTER runs identically on both paths —
// what a baseline CREATE TABLE would break is the aged path, where the CREATE
// is a no-op.
//
// The UPDATE is for trees that already ran the fourth value. `orphan_aged` was
// only ever written by the reconciling sweep and never by any create site, so
// reversing it is exact rather than a guess: the class goes back to what the
// create site stamped, and the aging that value was carrying is preserved in
// the new column instead of being thrown away. NOW() rather than NULL because
// those rows HAVE aged and merely had nowhere to say so — NULL is reserved for
// "still a live finding", and defaulting them to it would resurrect every
// retired orphan as a fresh alarm.
//
// Literal 'orphan_aged'/'orphan' rather than the protocol constants: the
// constant for the fourth value is deleted in this same change, and a migration
// is a historical record of what a database HELD, not a re-render of today's
// vocabulary. A migration that renders constants stops describing the past the
// moment somebody edits one. migrations.go imports no protocol for this reason,
// even though the rest of package store does.
func v61OrphanAgedAt(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS orphan_aged_at TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("add orders.orphan_aged_at: %w", err)
	}
	if _, err := tx.Exec(`
		UPDATE orders
		   SET origin_class   = 'orphan',
		       orphan_aged_at = COALESCE(orphan_aged_at, NOW())
		 WHERE origin_class = 'orphan_aged'`); err != nil {
		return fmt.Errorf("convert orphan_aged orders back to orphan: %w", err)
	}
	return nil
}

// v62SceneEdgeControlHandles adds the cubic-Bezier control handles to
// scene_edges.
//
// The verify checks ctrl2_y — the LAST column this adds, for the reason v59
// records: everything here runs in one transaction so a partial apply is not
// reachable, but a post-condition that passes while the tail is missing would
// be a self-heal that never heals, and which end it checks costs nothing to
// get right.
func v62SceneEdgeControlHandles(tx *sql.Tx) error {
	for _, col := range []string{"ctrl1_x", "ctrl1_y", "ctrl2_x", "ctrl2_y"} {
		if _, err := tx.Exec(
			`ALTER TABLE scene_edges ADD COLUMN IF NOT EXISTS ` + col + ` DOUBLE PRECISION`); err != nil {
			return fmt.Errorf("add scene_edges.%s: %w", col, err)
		}
	}
	return nil
}

// columnHasDefault reports whether a column carries a column default.
//
// Used as a migration post-condition. Returns false when the table or column
// is absent, which reads correctly for the verify: "there is no default here".
func columnHasDefault(q schema.Querier, table, column string) bool {
	var has bool
	q.QueryRow(
		`SELECT COALESCE(column_default IS NOT NULL, false)
		   FROM information_schema.columns
		  WHERE table_name = $1 AND column_name = $2`,
		table, column,
	).Scan(&has)
	return has
}

// v63DemandOriginProcessIDText converts demand_origins.process_id from the Edge
// SQLite row id to the Edge process NAME, matching process_styles.process_id,
// style_claims.process_id and PlantClaimsReport.ProcessID.
//
// THE USING CLAUSE IS A CAST AND NOT A LOOKUP, and it has to be: Core has no
// table mapping an Edge row id to an Edge process name — that mapping is exactly
// what did not exist and is the reason for the change. So any row that somehow
// predates this migration keeps its number as the string of that number, which
// is a value that joins nothing. That is the honest outcome and it costs nothing
// real, because no plant has run v59: the only databases this can touch are dev
// boxes and the sim, where the table is empty or disposable.
//
// The DEFAULT moves with the type. It was 0, meaning "no process"; ” means the
// same thing for a text column and matches what every other identity column on
// this table already uses for absence.
func v63DemandOriginProcessIDText(tx *sql.Tx) error {
	// DROP THE DEFAULT FIRST. Postgres will not re-type a column whose default
	// cannot be cast to the new type, and 0 -> text is exactly that case; the
	// error it gives ("default for column ... cannot be cast automatically")
	// names the default and not the column, which is a confusing place to land.
	if _, err := tx.Exec(
		`ALTER TABLE demand_origins ALTER COLUMN process_id DROP DEFAULT`); err != nil {
		return fmt.Errorf("drop demand_origins.process_id default: %w", err)
	}
	if _, err := tx.Exec(`
		ALTER TABLE demand_origins
		    ALTER COLUMN process_id TYPE TEXT
		    USING (CASE WHEN process_id = 0 THEN '' ELSE process_id::text END)`); err != nil {
		return fmt.Errorf("retype demand_origins.process_id to text: %w", err)
	}
	if _, err := tx.Exec(
		`ALTER TABLE demand_origins ALTER COLUMN process_id SET DEFAULT ''`); err != nil {
		return fmt.Errorf("set demand_origins.process_id default: %w", err)
	}
	return nil
}

// v64EdgeRegistryHostnameBinding adds the duplicate-edge detector's columns.
//
// Metadata-only on every plant: four nullable-or-non-volatile-defaulted adds on
// a table holding one row per station (Springfield: one). PG 11+ does not
// rewrite for these, which is the same property the B1 rehearsal measured
// across migrations 53-62.
//
// THE BACKFILL BINDS EACH LIVE PLANT TO THE BOX IT IS ALREADY ON. Without it,
// bound_hostname sits at ” and the first register after deploy claims it —
// same end state, but it means the deploy itself is a window in which a
// hostname change is accepted without comment. The whole guard is that no
// rebind happens without somebody being told, so it must not start life with
// one.
//
// The predicate is `hostname <> ”`: a row created by UpdateHeartbeat's minimal
// insert has never carried a hostname, so there is nothing to bind it to and ”
// correctly means "unclaimed".
func v64EdgeRegistryHostnameBinding(tx *sql.Tx) error {
	for _, ddl := range []string{
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS bound_hostname TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS conflict_hostname TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS conflict_count BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS conflict_at TIMESTAMPTZ`,
	} {
		if _, err := tx.Exec(ddl); err != nil {
			return fmt.Errorf("edge_registry column add: %w", err)
		}
	}
	if _, err := tx.Exec(
		`UPDATE edge_registry SET bound_hostname = hostname
		  WHERE bound_hostname = '' AND hostname <> ''`); err != nil {
		return fmt.Errorf("bind existing edge_registry rows to their current hostname: %w", err)
	}
	return nil
}

// LinesideBucketsUniqueConstraint is the name of the uniqueness constraint on
// lineside_buckets, declared once and used by BOTH homes — the baseline
// CREATE TABLE in postgres_ddl.go and v65 below.
//
// NAMED, NOT AUTO-NAMED, AND THAT IS THE POINT OF THE CONSTANT. An inline
// `UNIQUE (...)` gets a name Postgres derives from the column list, so a fresh
// database and a database migrated into the same shape end up with the same
// constraint under two different names. TestSchemaConvergesAcrossVintages
// compares canonicalised pg_dump output and Canonical does not strip
// constraint names — it sorts statements — so that difference is a
// convergence failure waiting for whoever next runs the docker suite.
const LinesideBucketsUniqueConstraint = "lineside_buckets_node_pair_style_part_key"

// v65LinesideBucketsDropStationFromKey removes `station` from the
// lineside_buckets uniqueness key, leaving
// (core_node_name, pair_key, style_id, part_number).
//
// THIS IS A PREREQUISITE OF PER-EDGE IDENTITY, NOT A FOLLOW-UP TO IT, and the
// distinction is the whole reason it lands now. `station` is a CONSTANT across
// a plant today — Springfield's edge_registry holds exactly one row and all
// 4 lineside_buckets rows, all 62 demand_registry rows and all 257
// inventory_delta_dedup rows carry the single value `plant-a.line-1`. A
// one-valued column is not a discriminator, so today's key is already
// (core_node_name, pair_key, style_id, part_number) in everything but
// spelling, and this migration merges zero rows.
//
// The day each edge gets a distinct id is the day it starts discriminating,
// and then the table breaks in a direction that hides itself:
//
//   - The three WRITE statements in ApplyLinesideBucketDelta are all
//     station-scoped — the conflict target, the negative-delta existence
//     check, and the qty=0 garbage collect.
//   - The two READ paths are station-BLIND — SystemUOPForPayload's bucket
//     term (service/inventory_system_count.go) and the per-node ledger
//     (service/inventory_lineside_ledger.go) both GROUP BY without ever
//     mentioning station.
//
// Move a process between edges with the column discriminating and the same
// physical bucket exists as two rows: the new edge's writes never GC the old
// edge's row, and the station-blind SUM counts both. An inflated on-hand total
// suppresses replenishment — the Springfield 74576 failure reached by another
// route, and one nobody would look for in a uniqueness constraint.
//
// THE REPO HAS ALREADY MADE AND FIXED THIS EXACT MISTAKE IN THIS EXACT KEY.
// v21 (Round-3 Obs 8) replaced `node_id BIGINT` because Edge's int64 namespace
// was being used as if it were Core's, producing the Springfield 6883
// stuck-bucket and the Hopkinsville Core-only orphan. `station` is the
// surviving half of that same key and the same mistake: an Edge-scoped
// identifier inside the identity of a Core-owned physical fact. Which node
// holds the parts is the fact; which Pi mentioned it is not.
//
// The column SURVIVES as attribute data — last reporter, useful forensics,
// same status `edge_registry.hostname` has. What it stops being is identity.
// It is deliberately NOT rewritten to some plant-level constant: Core has no
// plant identifier to write, and inventing one here would land a second
// identity concept ahead of the first.
//
// REFUSES RATHER THAN MERGES. If a database somehow does hold two rows
// differing only by station, they are two claims about one physical bucket and
// summing them would be the double-count this migration exists to prevent —
// while keeping one would silently discard counted parts. Springfield is
// measured clean (4 rows, 4 distinct keys). A plant that is not is a finding,
// and the deploy should stop and produce one.
func v65LinesideBucketsDropStationFromKey(tx *sql.Tx) error {
	var dupes int
	if err := tx.QueryRow(`
		SELECT COALESCE(SUM(n - 1), 0) FROM (
			SELECT count(*) AS n
			FROM lineside_buckets
			GROUP BY core_node_name, pair_key, style_id, part_number
			HAVING count(*) > 1
		) d`).Scan(&dupes); err != nil {
		return fmt.Errorf("check lineside_buckets for cross-station duplicates: %w", err)
	}
	if dupes > 0 {
		return fmt.Errorf(
			"lineside_buckets holds %d row(s) that differ only by `station` — dropping station from the "+
				"uniqueness key would merge them, and neither merge is safe: summing double-counts one "+
				"physical bucket, keeping one discards counted parts. This also contradicts the premise "+
				"of the change, which is that `station` is a single plant-wide value. Resolve the rows "+
				"first:\n"+
				"  SELECT station, core_node_name, pair_key, style_id, part_number, qty FROM lineside_buckets\n"+
				"   WHERE (core_node_name, pair_key, style_id, part_number) IN (\n"+
				"     SELECT core_node_name, pair_key, style_id, part_number FROM lineside_buckets\n"+
				"      GROUP BY 1,2,3,4 HAVING count(*) > 1)\n"+
				"   ORDER BY core_node_name, part_number, station", dupes)
	}

	// Drop whichever unique constraint currently carries `station`, by
	// introspection: it may be v21's explicit name or the baseline's
	// auto-generated one, and which of the two a given database has depends on
	// the vintage it was created at. Same pg_constraint pattern v21 used, one
	// step narrower — only constraints whose definition mentions the column.
	if _, err := tx.Exec(`
		DO $$
		DECLARE c RECORD;
		BEGIN
			FOR c IN
				SELECT con.conname
				FROM pg_constraint con
				JOIN pg_class rel ON rel.oid = con.conrelid
				WHERE rel.relname = 'lineside_buckets'
				  AND con.contype = 'u'
				  AND pg_get_constraintdef(con.oid) LIKE '%station%'
			LOOP
				EXECUTE 'ALTER TABLE lineside_buckets DROP CONSTRAINT ' || quote_ident(c.conname);
			END LOOP;
		END $$`); err != nil {
		return fmt.Errorf("drop station-bearing lineside_buckets unique constraint: %w", err)
	}

	// Add the station-free constraint under its declared name. Guarded because
	// Postgres has no ADD CONSTRAINT IF NOT EXISTS, and because a fresh
	// database got this constraint from the baseline before the migration
	// pipeline ran.
	if _, err := tx.Exec(fmt.Sprintf(`DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint con
				JOIN pg_class rel ON rel.oid = con.conrelid
				WHERE rel.relname = 'lineside_buckets' AND con.contype = 'u'
			) THEN
				ALTER TABLE lineside_buckets
					ADD CONSTRAINT %s UNIQUE (core_node_name, pair_key, style_id, part_number);
			END IF;
		END $$`, LinesideBucketsUniqueConstraint)); err != nil {
		return fmt.Errorf("add station-free lineside_buckets unique constraint: %w", err)
	}
	return nil
}

// v66EdgeIdentity splits the one string that was doing three jobs.
//
// THE COLUMN ADDS ARE METADATA-ONLY. Six adds, all either nullable or
// non-volatile-defaulted, on a table holding one row per station (Springfield:
// one, measured). PG 11+ does not rewrite for these — the same property the B1
// rehearsal measured across 53-62 and v64 relied on.
//
// THE BACKFILL IS THE WHOLE COMPATIBILITY WINDOW, and it is one line:
//
//	station_uid = station_id
//
// After it runs, the legacy Edge at both plants — which sends
// `station_id: plant-a.line-1` and knows nothing about uids — registers by a
// uid that IS 'plant-a.line-1', so `WHERE station_uid = $1` finds the row it
// has always found. "Core accepts either" is not a branch anywhere in the
// code; it is this UPDATE making the two spellings the same string for one
// deploy. That is why guards 1-3 can ship in their final form NOW and the
// separate deploy only has to delete a recovery branch — there is no dual
// acceptance path to unwind.
//
// The uid stops being the legacy string at enrollment, which is a deliberate
// human act (Core mints, an operator puts it in shingoedge.yaml). Until then
// the plant runs on a uid that reads like its old name, which is exactly the
// behaviour a rollback wants.
//
// display_name = station_id for the same reason: the operator-facing string
// starts as what the operator already sees, and is free to change from the
// first minute WITHOUT touching anything the wire or the history is keyed on.
// That is the property the rename case never had.
//
// bound_at = registered_at where a hostname binding already exists, so v64's
// leases carry a plausible age instead of NULL. bound_instance stays ” — no
// Edge has ever sent one, and inventing a value would make the first register
// after deploy look like a lease MOVE rather than the first claim it is.
//
// line_ids IS DROPPED, and dropping it is the retirement rather than half of
// one. Leaving the column would leave Springfield's stored ["line-1"] in place
// and the phantom dashboard scope 'plant-a.line-1.line-1' with it; the field
// shipped []string{cfg.LineID} regardless of any station override, so it never
// carried information, only a wrong composition. Its sole consumer
// (apiStations) is deleted in the same commit.
func v66EdgeIdentity(tx *sql.Tx) error {
	for _, ddl := range []string{
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS station_uid TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS bound_instance TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS prev_instance TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS bound_at TIMESTAMPTZ`,
	} {
		if _, err := tx.Exec(ddl); err != nil {
			return fmt.Errorf("v66 edge_registry column add: %w", err)
		}
	}
	if _, err := tx.Exec(
		`UPDATE edge_registry
		    SET station_uid  = CASE WHEN station_uid  = '' THEN station_id ELSE station_uid END,
		        display_name = CASE WHEN display_name = '' THEN station_id ELSE display_name END,
		        bound_at     = CASE WHEN bound_at IS NULL AND bound_hostname <> ''
		                            THEN registered_at ELSE bound_at END`); err != nil {
		return fmt.Errorf("v66 backfill edge identity from the legacy station id: %w", err)
	}
	if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS edge_registry_station_uid_key
		ON edge_registry (station_uid) WHERE station_uid <> ''`); err != nil {
		return fmt.Errorf("v66 station_uid unique index: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE edge_registry DROP COLUMN IF EXISTS line_ids`); err != nil {
		return fmt.Errorf("v66 drop retired line_ids: %w", err)
	}
	return nil
}

// v67EdgeClaim adds the acknowledgement mark, and it is the schema half of
// letting an edge introduce itself.
//
// # WHY THIS EXISTS, AND WHY IT IS NOT A REVERSION
//
// v66 made Core the only minter of station identity, and the enrollment deploy
// deleted the branch that let an unknown edge register. Both were right about
// the defect they were closing: a station id DERIVED FROM TWO CONFIG DEFAULTS
// was the same string on every unconfigured Pi in the fleet, so a second box
// did not collide with the first — it took turns owning the first one's row,
// and the clause that let it do so erased the evidence there had been two.
//
// But closing that shut something else that was never the problem: an edge
// being able to come up AT ALL without a human first fetching a value from
// another system. That property is what made an edge deployable by whoever was
// holding the SD card, and losing it moves a distributed-identity concept onto
// the shop floor, where it does not belong.
//
// THE DISTINCTION THE ORIGINAL FIX MISSED IS BETWEEN COLLISION AND CREATION.
// The danger was never that a machine could create a row. It was that it could
// create THE SAME row as another machine, because the string was derived rather
// than drawn. An edge that mints 64 bits of randomness cannot take over another
// station's row no matter how many are deployed — it can only ever make its
// own. So the machine may introduce itself; what it may not do is assert WHICH
// station it is. That remains a human act, and this column is where the human's
// answer is recorded.
//
// NULL = introduced, running, unacknowledged. A timestamp = somebody looked at
// it and said what it is.
//
// THE BACKFILL SETS EVERY EXISTING ROW CLAIMED, and that is not a convenience.
// Every row that exists when this runs got there one of two ways: an operator
// called Enroll, or v66 backfilled it from the station id a plant has been
// running on for months. Both are acknowledged by definition. Leaving them NULL
// would open the deploy by announcing that both live plants are unidentified,
// which is false and is exactly the kind of alarm that teaches people to ignore
// the column.
func v67EdgeClaim(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS claimed_at TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("v67 add claimed_at: %w", err)
	}
	if _, err := tx.Exec(
		`UPDATE edge_registry SET claimed_at = registered_at WHERE claimed_at IS NULL`); err != nil {
		return fmt.Errorf("v67 backfill claimed_at from registered_at: %w", err)
	}
	return nil
}

// v68SupplyRefusals adds Core's record of supply refusals.
//
// WHY CORE HOLDS THIS AT ALL. Every other fact on this table's subject matter is
// something Core can compute: how many bins exist, what a style needs, whether a
// pool is dry. This one it cannot. Shingo's coverage is a SUBSET of the greater
// Martinrea system — material in receiving, on an unscanned rack, in an untracked
// tote is invisible in both directions — so "there are none" is a statement only
// a person who walked the floor can make. Core stores it because it is the one
// inventory fact in the system with a human author, and because it is the only
// bridge across that gap that could ever close it.
//
// Two consumers beyond the round trip, both owner-stated: cross-edge supply, and
// Core-side operators seeing what happened.
//
// NOT open-state-only, unlike the edge's mirror. The edge deletes on resolution
// because it renders live cards; Core keeps history, which is the same division
// demand_origins already draws — "the history lives on Core, which is the service
// that keeps history."
func v68SupplyRefusals(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS supply_refusals (
		    id              BIGSERIAL PRIMARY KEY,
		    loader_node     TEXT NOT NULL,
		    payload_code    TEXT NOT NULL,
		    station_id      TEXT NOT NULL DEFAULT '',
		    refused_at      TIMESTAMPTZ NOT NULL,
		    refused_by      TEXT NOT NULL DEFAULT '',
		    ack_at          TIMESTAMPTZ,
		    ack_choice      TEXT NOT NULL DEFAULT '',
		    ack_process_id  TEXT NOT NULL DEFAULT '',
		    closed_at       TIMESTAMPTZ,
		    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		-- One OPEN refusal per card. Partial, so history accumulates behind it:
		-- a card refused, resolved and refused again is two rows, which is the
		-- point of Core keeping history at all.
		CREATE UNIQUE INDEX IF NOT EXISTS idx_supply_refusals_open
		    ON supply_refusals (loader_node, payload_code) WHERE closed_at IS NULL;
		CREATE INDEX IF NOT EXISTS idx_supply_refusals_payload
		    ON supply_refusals (payload_code, refused_at DESC);
	`)
	return err
}

// v71OrdersUUIDUnique replaces the plain edge_uuid index with the partial unique
// one the plants already run.
//
// Two orders sharing an edge_uuid is not a shape this system has a story for:
// GetByUUID resolves the ambiguity with `ORDER BY id DESC LIMIT 1`, so a
// duplicate silently makes every lookup pick the newer row — including the
// ownership check behind cancel and release, which would then act on an order
// nobody named.
//
// Empty is excluded rather than cleaned up. A blank edge_uuid means "no Edge
// asked for this"; several rows can honestly be blank at once, and rewriting
// history to satisfy an index would be inventing identifiers for orders that
// never had one.
func v71OrdersUUIDUnique(tx *sql.Tx) error {
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_orders_uuid`); err != nil {
		return fmt.Errorf("drop plain idx_orders_uuid: %w", err)
	}
	if _, err := tx.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_uuid ON orders(edge_uuid) WHERE edge_uuid <> ''`); err != nil {
		return fmt.Errorf("create unique idx_orders_uuid: %w", err)
	}
	return nil
}

// v72StationCoreOperator renames the operator screen's station id everywhere a
// database stores it.
//
// The screen is the operator's, not a "spot" anything — "spot order" was never
// a word anyone at a plant used. The rename is cheap on the code side, because
// nothing reads the literal: the class each order belongs to is stamped at the
// create site, so no downstream branch depends on the spelling.
//
// It is NOT cheap on the data side, which is why this migration exists rather
// than a forward-only change of the two write sites. Every one of these tables
// is grouped or filtered by the exact string:
//
//   - orders.station_id — the orphan-by-site summary GROUPs BY it, so a
//     forward-only rename splits one station into two rows forever, and every
//     count, and the oldest-live timestamp with them.
//   - mission_telemetry.station_id — copied from the order's station, so it
//     splits exactly the same way.
//   - dashboards.stations_json — a saved board naming the old string matches
//     nothing once new orders carry the new one. The board does not break; it
//     goes BLANK, which is this system's signature failure and the reason the
//     whole campaign exists.
//   - cell_config.station — cross-filtered against the dashboard scope above,
//     so the two have to move together or a heartbeat board empties.
//
// The station picker needs no migration: it is SELECT DISTINCT over
// orders.station_id, so it offers the new name the moment the first statement
// below commits.
//
// Idempotent by construction: every statement is conditional on finding the OLD
// value, so a re-run matches nothing. That matters more than usual here — a
// failing verify re-runs the migration on every boot, and a data migration that
// is not safe to repeat would compound each time.
//
// stations_json is TEXT holding a JSON array of bare strings, so the rename is
// a replace of the QUOTED token. The quotes are what make it exact: they pin
// the match to a whole element, and no other station id contains this one.
//
// Historical edge_uuid strings keep the old spelling. They are identifiers that
// were minted, not fields that describe anything, and rewriting them would be
// inventing a past.
func v72StationCoreOperator(tx *sql.Tx) error {
	for _, s := range []struct{ what, stmt string }{
		{"orders.station_id",
			`UPDATE orders SET station_id = 'core-operator' WHERE station_id = 'core-spot'`},
		{"mission_telemetry.station_id",
			`UPDATE mission_telemetry SET station_id = 'core-operator' WHERE station_id = 'core-spot'`},
		{"cell_config.station",
			`UPDATE cell_config SET station = 'core-operator' WHERE station = 'core-spot'`},
		{"dashboards.stations_json",
			`UPDATE dashboards SET stations_json = replace(stations_json, '"core-spot"', '"core-operator"')
			  WHERE stations_json LIKE '%"core-spot"%'`},
	} {
		if _, err := tx.Exec(s.stmt); err != nil {
			return fmt.Errorf("v72 rename %s: %w", s.what, err)
		}
	}
	return nil
}

// noCoreSpotLeft reports whether the old station id is gone from every table
// that stores one.
//
// EXISTS rather than counts, and one round trip rather than four: this runs on
// every Core startup for every applied migration, and the answer is the same
// either way.
func noCoreSpotLeft(q schema.Querier) bool {
	var clean bool
	if err := q.QueryRow(`
		SELECT NOT (
		       EXISTS (SELECT 1 FROM orders            WHERE station_id = 'core-spot')
		    OR EXISTS (SELECT 1 FROM mission_telemetry WHERE station_id = 'core-spot')
		    OR EXISTS (SELECT 1 FROM cell_config       WHERE station    = 'core-spot')
		    OR EXISTS (SELECT 1 FROM dashboards        WHERE stations_json LIKE '%"core-spot"%')
		)`).Scan(&clean); err != nil {
		return false
	}
	return clean
}

// v73OrdersUUIDPlain restores the plain not-blank predicate v71 always intended.
//
// v71 made edge_uuid unique on the sound grounds that two orders sharing one is
// a shape with no story: GetByUUID resolves the ambiguity with ORDER BY id DESC,
// so the ownership check behind cancel and release acts on an order nobody
// named. v71 discovered too late that two edge_uuid values in this system were
// not identities at all but structural names built from other rows, and neither
// was unique: compound children ("<parent>-step-n>") and the synthetic restore
// parent ("restore-<parentID>-<binID>"). v71 was therefore shipped with a narrow
// exemption for the restore prefix while compound children were made to mint a
// real UUID (dispatch/compound.go).
//
// That was always temporary. This merge retires the restore-blockers subsystem
// wholesale — restore_listeners.go, the pending_restocks table, and the derived
// "restore-%d-%d" format with them — replacing the crash recovery with durable
// lane-hold reservation rows. With no live code creating restore names and no
// restore history at either plant, the exemption has nothing to protect, so the
// index goes back to the plain predicate and UUID means UUID for every order:
//
//	WHERE edge_uuid <> ''
//
// The verify confirms the index is both unique AND free of the restore
// exemption, so a self-heal re-run can never silently leave the carve-out in.
// v73OrdersUUIDUniqueExemptRestore is main's v73, carried here unchanged so the
// two trees agree on what version 73 did. Its effect is undone by v89.
func v73OrdersUUIDUniqueExemptRestore(tx *sql.Tx) error {
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_orders_uuid`); err != nil {
		return fmt.Errorf("drop idx_orders_uuid: %w", err)
	}
	if _, err := tx.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_uuid ON orders(edge_uuid)
		     WHERE edge_uuid <> '' AND edge_uuid NOT LIKE 'restore-%'`); err != nil {
		return fmt.Errorf("create restore-exempt idx_orders_uuid: %w", err)
	}
	return nil
}

// v89OrdersUUIDPlain retires the restore exemption. This is the change that used
// to be numbered 73 on this branch.
func v89OrdersUUIDPlain(tx *sql.Tx) error {
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_orders_uuid`); err != nil {
		return fmt.Errorf("drop idx_orders_uuid: %w", err)
	}
	if _, err := tx.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_uuid ON orders(edge_uuid)
		     WHERE edge_uuid <> ''`); err != nil {
		return fmt.Errorf("create idx_orders_uuid: %w", err)
	}
	return nil
}

// v74LoaderFunnelWindows moves the multi-window setting onto the loader.
//
// It lived on the Edge as one plant-wide config key, which could only ever
// answer the question for every loader at once. Two shared-window loaders in the
// same plant have no reason to agree: spreading empties across windows is a
// property of how a particular loader is fed, not of the site.
//
// The column states the RESTRICTION (funnel to one window) rather than the
// capability, so its DEFAULT FALSE means "spread" — which is what the unset Edge
// key already resolved to. Applying this therefore changes nothing anywhere, and
// the same false-is-the-default-and-the-default-is-safe property holds for the
// Go zero value, the wire, and the Edge cache.
//
// Nullable was rejected: a NULL here would mean "ask the config", which is the
// two-sources-of-truth shape this migration exists to end.
func v74LoaderFunnelWindows(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS funnel_windows BOOLEAN NOT NULL DEFAULT FALSE`); err != nil {
		return fmt.Errorf("v74 funnel_windows: %w", err)
	}
	return nil
}

// v75LoaderCarrierMix gives a loader a declared carrier mix.
//
// Until now a loader said nothing about carrier types at all. What it would
// accept fell out of the payload it was loading — payload_bin_types maps a part
// to its allowed types, and a part with no rules matches anything. That works
// while a loader runs one carrier type and silently does the wrong thing when it
// does not: the opportunistic empty is staged payload-BLANK on purpose, so the
// operator can pick the part at load time, and a blank payload makes the type
// rule match everything. A five-window loader meant to hold three of one type
// and two of another had nowhere to say so.
//
// TWO TABLES, BECAUSE THERE ARE TWO QUESTIONS AND THEY HAVE DIFFERENT ANSWERS.
//
// bin_loader_quotas is INTENT, and it belongs to the loader: "I want three
// 45x48, one 32x32 and one tote on hand." It is a preference, NOT a cap — the
// never-2N budget (carriers in flight plus resident must not exceed the window
// count) is untouched and stays the only limit on how many carriers exist. The
// quota decides WHICH type to fetch next inside that limit. That distinction is
// the reason this is safe to add: as a cap it would move the counting into the
// seam that the 2026-07-31 over-ordering incident was about; as a preference the
// seam counts exactly as it does today.
//
// A quota total may be LESS than the window count, and that is a legitimate
// thing to say — "four carriers at a five-window loader" — which had no
// expression before. A total greater than the window count is capped by the
// windows and never over-fetches.
//
// bin_loader_home_bin_types is PHYSICAL, and it belongs to the window: "this
// slot fits a 45x48 or a tote." A SET, not one type, because a slot can take
// more than one. Empty means the slot takes anything, which is what every slot
// does today.
//
// The two compose at fetch time: what is the loader short of, filtered by what
// this window can physically take. If the quota wants a type the free window
// cannot hold, the next shortfall that window CAN hold is used instead.
//
// Both tables start empty and empty is today's behaviour, so applying this
// changes nothing at any plant until somebody configures a loader.
//
// bin_type_id carries a real foreign key, unlike bin_uop_audit's deliberately
// unreferenced loader_id: a bin type is catalog data an operator picks from a
// list, not an event stamp that has to outlive an archive.
func v75LoaderCarrierMix(tx *sql.Tx) error {
	if _, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS bin_loader_quotas (
			loader_id   BIGINT  NOT NULL REFERENCES bin_loaders(id) ON DELETE CASCADE,
			bin_type_id BIGINT  NOT NULL REFERENCES bin_types(id)   ON DELETE CASCADE,
			want        INTEGER NOT NULL DEFAULT 0 CHECK (want >= 0),
			PRIMARY KEY (loader_id, bin_type_id)
		)`); err != nil {
		return fmt.Errorf("v75 bin_loader_quotas: %w", err)
	}
	// KEYED ON THE POSITION NODE ALONE, no loader_id. bin_loader_homes carries
	// UNIQUE(position_node_id) — one loader per member node — so the node
	// identifies the window by itself and carrying the loader too would be a
	// second copy of a fact that can disagree. It also would not work: a
	// composite foreign key needs a matching unique constraint on the referenced
	// table, and the pair does not have one. The first draft had both and the
	// migration was refused, which is the constraint doing its job.
	if _, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS bin_loader_home_bin_types (
			position_node_id BIGINT NOT NULL REFERENCES bin_loader_homes(position_node_id) ON DELETE CASCADE,
			bin_type_id      BIGINT NOT NULL REFERENCES bin_types(id) ON DELETE CASCADE,
			PRIMARY KEY (position_node_id, bin_type_id)
		)`); err != nil {
		return fmt.Errorf("v75 bin_loader_home_bin_types: %w", err)
	}
	return nil
}

// uuidIndexExemptsRestore reports whether idx_orders_uuid already carries the
// restore exemption. Like uuidIndexIsUnique, this reads the definition rather
// than the index's existence — the index exists either way and what changed is
// its predicate.
func uuidIndexExemptsRestore(q schema.Querier) bool {
	var def string
	if err := q.QueryRow(
		`SELECT indexdef FROM pg_indexes WHERE indexname = 'idx_orders_uuid'`).Scan(&def); err != nil {
		return false
	}
	return strings.Contains(def, "UNIQUE") && strings.Contains(def, "restore-")
}

// uuidIndexIsUnique reports whether idx_orders_uuid is already the unique form.
// Plain ColumnExists/IndexExists cannot answer this — the index exists either
// way, and what changed is its definition — so the check reads the definition.
func uuidIndexIsUnique(q schema.Querier) bool {
	var def string
	if err := q.QueryRow(
		`SELECT indexdef FROM pg_indexes WHERE indexname = 'idx_orders_uuid'`).Scan(&def); err != nil {
		return false
	}
	return strings.Contains(def, "UNIQUE")
}

// v76LaneOccupancyKind adds 'occupancy' to the reservations resource_kind
// vocabulary: the second of the two lane holds.
//
// A reshuffle's CLAIM on a lane and a robot's PRESENCE in it are different
// facts. The claim (a mouth row, mode='dig') is owned by the compound parent
// and spans the whole dig — several legs, several pickups and dropoffs.
// Presence is owned by ONE child, starts when Core dispatches it into the lane,
// and ends when that child places its bin and leaves. Conflating them is what
// forced reshuffles to run one robot at a time: the only way to guarantee a
// single robot inside was to let a single child exist.
//
// A separate resource_kind rather than another mode on the mouth row, because
// the two obey different admission rules. Mouth modes arbitrate WHO MAY CLAIM a
// lane and dig excludes everyone — a child taking a mouth row on its own
// parent's dig-held lane would collide with the parent. Occupancy answers a
// different question ("is anyone inside right now") and must be able to coexist
// with the claim that authorised it.
//
// node_id points at the LANE, matching mouth rows, so the existing
// (resource_kind, node_id) index serves it. It is deliberately not keyed on a
// lane column in some other table: the unit a robot occupies is whatever the
// structure says it is, and under a block shape that may be an aisle or a
// column rather than a lane. Widening that later is a change of which node id
// goes in the row, not a change of schema.
//
// Adding a value to a CHECK constraint is not idempotent the way ADD COLUMN IF
// NOT EXISTS is, so both constraints are dropped and recreated. Existing rows
// are unaffected: every current row is bin/slot/mouth and satisfies the wider
// constraint too.
func v76LaneOccupancyKind(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE reservations DROP CONSTRAINT IF EXISTS reservations_resource_kind_check`); err != nil {
		return fmt.Errorf("drop resource_kind check: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE reservations ADD CONSTRAINT reservations_resource_kind_check
		CHECK (resource_kind = ANY (ARRAY['bin', 'slot', 'mouth', 'occupancy']))`); err != nil {
		return fmt.Errorf("add resource_kind check: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE reservations DROP CONSTRAINT IF EXISTS reservations_kind_target_check`); err != nil {
		return fmt.Errorf("drop kind_target check: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE reservations ADD CONSTRAINT reservations_kind_target_check
		CHECK (
			(resource_kind = 'bin' AND bin_id IS NOT NULL AND node_id IS NULL)
			OR (resource_kind = ANY (ARRAY['slot', 'mouth', 'occupancy']) AND node_id IS NOT NULL AND bin_id IS NULL)
		)`); err != nil {
		return fmt.Errorf("add kind_target check: %w", err)
	}
	return nil
}

// v78DropPendingLaneExtensions removes the expose bridge's table.
//
// The table held ONE row per complex dig that had finished in expose mode: the
// bin it had just uncovered, and the slot that bin was expected to leave from. It
// existed so a dig's lane lock could be TRANSFERRED to the complex parent and
// released later, when that parent came back through ResumeCompound for the bin —
// the post-compound, pre-pickup re-burial window.
//
// THE DEMAND COMES BACK AGAIN (PLAN §R.91), AND THE TABLE IS STILL RIGHTLY
// GONE. This paragraph read: "Nothing comes back any more. Under the two-shape
// ruling a dig is a service to a LANE, so the demand is never re-parented into
// its own dig; the lane is released at the compound's terminal like every other
// dig's." The first sentence is false again — every demand that creates a dig
// becomes its parent and resumes through ResumeCompound.
//
// What is NOT back is the side table, and that is the part this migration is
// about. The bridge parked a fact — which bin, leaving from which slot — in a
// row, so that a later resume could find it and release the lane. The window is
// now closed at the moment it opens instead: the compound's terminal arm
// converts the dig's own mouth row into the parent's OUTBOUND hold before it
// releases anything (gate 2, dispatch/dig_lock_release.go). One row, already
// owned by the order that needs it, inside that order's lifetime — so there is
// nothing to park and nothing to look up afterwards.
//
// The other fact the table protected (do not wall in a bin somebody is coming
// for) is carried by CLAIMS — see store.SlotsBlockedByHardClaims, which asks the
// store selector's own burial clause.
//
// DROPPED RATHER THAN LEFT EMPTY. A table nothing writes and nothing reads is a
// thing the next reader has to work out the deadness of; the schema is a claim
// about what the system is, and this is no longer part of it. The v24 migration
// that CREATED it is left exactly where it is — migrations are history, and
// rewriting history is not how a database gets to a known state.
//
// IF EXISTS because a database seeded after this migration landed never had it.
func v78DropPendingLaneExtensions(tx *sql.Tx) error {
	_, err := tx.Exec(`DROP TABLE IF EXISTS pending_lane_extensions`)
	return err
}

// v81EpisodeRoleVocabulary rewrites demand_origins so an episode is PRODUCE or
// CONSUME, which are the claim's own two roles, instead of SUPPLY or EVACUATE,
// which were a second vocabulary for the same fact.
//
// ── WHY THERE WAS A SECOND VOCABULARY, AND WHAT IT COST ───────────────────
//
// A claim has exactly one role, so an episode was only ever one direction: the
// direction was never independent information, it was a synonym chosen at each
// mint site. protocol/episode_key.go's own header warns that two spellings of
// one identity is how they drift, and that the drift is SILENT — a mismatched
// key does not error, it just fails to find the open episode.
//
// It drifted exactly there. backfillCellOrigin built its join key with the
// supply spelling while a produce cell only ever opens in the other one, so the
// join asked for `cell|PRESS-2|PANEL-B|supply` against an open row reading
// `cell|PRESS-2|PANEL-B|evacuate` and could not match, ever. Every sequential
// backfill in the plant reached Core with no origin and landed as an orphan.
// The tree also carried a hand-written dictionary back the other way, in
// demand_reconciler.go, translating the episode's word into the claim's field
// that the word came from.
//
// ── WHY THIS MIGRATION IS OWED AT ALL ─────────────────────────────────────
//
// episode_key.go says these strings are "FREE TO CHANGE, AND ONLY UNTIL THE
// FIRST DEPLOY", on the evidence that no plant had run migration 59 and so no
// stored key existed to invalidate. THAT PRECONDITION HAS EXPIRED: Springfield
// is at schema_migrations 67 (DEPLOY-WATCH-LIST-2026-07-27), and 59 is the
// migration that creates demand_origins. Its history is stored in the old
// spelling, so the note's own terms make this a migration.
//
// ── WHY IT IS SAFE, STATED RATHER THAN ASSUMED ────────────────────────────
//
// NOTHING RE-PARSES A STORED CELL KEY. protocol.ParseEpisodeKey is called on
// Core only for INBOUND wire messages (messaging/demand_origin_handler.go) and
// on Edge only for the CHANGEOVER kind, whose keys this does not touch. So the
// rewrite cannot break a reader mid-flight; it changes what history says, and
// history is read by the episode surface, which renders the value.
//
// AN EPISODE OPEN ACROSS THE DEPLOY STILL CLOSES. Edge's reconciling sweep
// iterates the open ROWS and closes each off its own stored key rather than
// reconstructing one, so a row written before the cutover is closed by the key
// it was written with. That was already the answer to renaming a process
// mid-episode; it is the answer here too.
//
// THE PARTIAL UNIQUE INDEX IS NOT AT RISK. It is on demand_origins(episode_key)
// WHERE closed_at IS NULL. This rewrite is injective — supply and evacuate map
// to distinct roles, and no cell key already ends in a role word, because until
// this commit the parser rejected any fourth component that was not one of the
// two leg words. So two rows cannot collide onto one key.
//
// SCOPED BY PREFIX, not by a bare value match. Only cell keys carry this
// component; threshold and changeover keys have their own shapes and their
// direction column is empty. Matching on the value alone would be a predicate
// that happens to be equivalent today and stops being so the moment any other
// kind stores a word in that column.
func v81EpisodeRoleVocabulary(tx *sql.Tx) error {
	for _, m := range []struct{ from, to string }{
		{"supply", "consume"},
		{"evacuate", "produce"},
	} {
		if _, err := tx.Exec(`
			UPDATE demand_origins
			   SET episode_key = left(episode_key, length(episode_key) - length($1)) || $2,
			       direction   = $2
			 WHERE episode_key LIKE 'cell|%'
			   AND episode_key LIKE '%|' || $1`, m.from, m.to); err != nil {
			return fmt.Errorf("rewrite %s episodes to %s: %w", m.from, m.to, err)
		}
		// The direction column on its own, for any row whose key was already
		// rewritten (a re-run) or whose key is not a cell key but whose column
		// somehow carries a leg word. Idempotent either way.
		if _, err := tx.Exec(
			`UPDATE demand_origins SET direction = $2 WHERE direction = $1`, m.from, m.to); err != nil {
			return fmt.Errorf("rewrite %s direction column to %s: %w", m.from, m.to, err)
		}
	}
	return nil
}

// noLegSpelledEpisodesLeft is v87's post-condition: no demand_origins row still
// carries the retired leg vocabulary, in either the key or the column.
//
// It reads the DATA rather than a schema object, because v87 changes no schema
// object — ColumnExists and IndexExists cannot answer a question about values.
// A read failure answers FALSE, which re-runs an idempotent migration; the
// opposite default would record a migration as applied on a database it could
// not see.
func noLegSpelledEpisodesLeft(q schema.Querier) bool {
	var n int
	if err := q.QueryRow(`
		SELECT count(*) FROM demand_origins
		 WHERE direction IN ('supply', 'evacuate')
		    OR episode_key LIKE '%|supply'
		    OR episode_key LIKE '%|evacuate'`).Scan(&n); err != nil {
		return false
	}
	return n == 0
}

// v82DestinationResolvedAt records WHEN the store-slot selector chose an order's
// destination, so the burial tripwire can stop guessing.
//
// ── WHAT IT FIXES, IN ONE SENTENCE ────────────────────────────────────────
//
// The tripwire asked "did this claim exist when the placing order was COMMITTED
// TO THE FLEET" and reported everything else as a GUARD BYPASS. But the selector
// does not run at commit — at intake it runs before the order row is even
// inserted — so every claim landing between the choice and the dispatch was an
// accusation against code that had done exactly the right thing.
//
// Measured on the lane-stress rig 2026-08-15: order 53 resolved onto LSC_032 at
// 03:46:54.344 and committed at 03:46:54.385. The claim it was accused of
// ignoring belonged to order 54, which DID NOT EXIST until 03:46:54.475. The
// only should-be-zero counter in this instrument read 1, for a race no guard
// could have won.
//
// ── NULLABLE, AND THAT IS THE COMPATIBILITY STORY ─────────────────────────
//
// No backfill, and none is possible: the moment was never recorded, so there is
// nothing to recover for orders that already exist. NULL means "not chosen at
// intake", which is also the honest answer for the two populations that legitimately
// have no stamp — a sender that named a concrete node, and a group that was full
// at intake so planMove resolves it at dispatch. The tripwire falls back to
// fleet-commit for all of them, which is precisely what it does today.
func v82DestinationResolvedAt(tx *sql.Tx) error {
	_, err := tx.Exec(
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS destination_resolved_at TIMESTAMPTZ`)
	return err
}

// migrationList is the numbered migration chain, as DATA.
//
// EXTRACTED SO IT HAS A SECOND READER. It once lived inside the private
// versioned runner (now protocol/migrate), where the only thing that could
// see it was the loop that ran it — and a property OF the list (no two
// entries with contradictory post-conditions) had nowhere to be asserted
// from. v24 and v85 spent an unknown number of boots re-running each other
// because of that.
func migrationList() []migration {
	return []migration{
		// v1–v7: legacy migrations. verify=nil — these are old, the
		// schema they install is varied and partially data-shaped, and
		// any drift is operator-driven on ancient DBs nobody has
		// anymore. If a plant ever proves otherwise, add verify here.
		{1, "convert boolean columns to native BOOLEAN", v1BooleanColumns, nil},
		{2, "add depth column to nodes", v2DepthColumn, nil},
		{3, "drop dead columns", v3DropDeadColumns, nil},
		{4, "drop vestigial payload_id from orders", v4DropOrderPayloadID, nil},
		{5, "backfill mission telemetry for completed orders", v5MissionTelemetryBackfill, nil},
		{6, "consolidate legacy migrations", v6LegacyConsolidation, nil},
		{7, "drop vestigial default_manifest_json from payloads", v7DropDefaultManifestJSON, nil},

		// v8+: simple column-adding migrations. Verify is a single
		// information_schema query — cheap and reliable.
		{8, "add payload_code column to orders", v8OrderPayloadCode,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "payload_code") }},
		{9, "create order_bins junction table for multi-bin complex orders", v9OrderBins,
			func(q schema.Querier) bool { return schema.TableExists(q, "order_bins") }},
		{10, "add wait_index column to orders for multi-wait complex orders", v10OrderWaitIndex,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "wait_index") }},

		// v11–v13: FK fixes. Verify would inspect
		// information_schema.referential_constraints which is fiddly
		// and the failure mode is rare (a wrong FK on a fresh DB).
		// Leave nil — if a plant hits it, write the verify then.
		{11, "fix payload_bin_types FK to reference payloads instead of blueprints", v11FixPayloadBinTypesFK, nil},
		{12, "fix payload_manifest FK to reference payloads instead of blueprints", v12FixPayloadManifestFK, nil},
		{13, "fix node_payloads FK to reference payloads instead of blueprints", v13FixNodePayloadsFK, nil},

		// v14+: bin-transit-state migrations. These ARE the ones the
		// plant ALN_001-class deploy bug damaged, so verify is
		// non-negotiable here.
		{14, "add process_node column to orders", v14OrderProcessNode,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "process_node") }},
		{15, "add bin transit synthetic node and bins.anomaly_at", v15BinTransitState,
			verifyV15BinTransitState},
		{16, "add queue_reason column to orders", v16OrderQueueReason,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "queue_reason") }},

		// v17: UOP bin-as-truth refactor — audit log + delta apply
		// infrastructure, in final shape. Pre-production rollout
		// collapsed the staged Phases 0–4 sub-migrations into a
		// single migration once the design stabilized; the staged
		// versions never ran against a production DB.
		//
		// Net effect of v17 = v17a + v18 + v20 (auth-only) + v21
		// from the original plan: bin_uop_audit table with metadata
		// column; lineside_buckets table; inventory_delta_dedup
		// table. The shadow column / shadow table / per-station
		// flip flag are absent — they served the rollable cutover
		// machinery, which we don't need without a production
		// audience.
		// The ledger table is checked by BOTH names. A postcondition is
		// re-verified on every boot, long after its own migration ran, so
		// after v95 renames bin_uop_audit -> bin_uop_ledger this has to hold
		// against the new name — while a database that has not reached v95 yet
		// still has the old one.
		{17, "uop bin-as-truth: ledger + delta apply infrastructure", v17UOPBinAsTruth,
			func(q schema.Querier) bool {
				return binUOPLedgerTableExists(q) &&
					schema.TableExists(q, "lineside_buckets") &&
					schema.TableExists(q, "inventory_delta_dedup") &&
					binUOPLedgerColumnExists(q, "metadata")
			}},
		{18, "add skip_auto_confirm column to orders", v18OrderSkipAutoConfirm,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "skip_auto_confirm") }},
		{19, "promote retrieve_empty from payload_desc magic string to OrderType", v19PromoteRetrieveEmptyOrderType, nil},

		// v20: UOP-threshold replenishment (C-push).
		//   - lineside_buckets.payload_code lets Core sum bins +
		//     buckets per payload for SystemUOPForPayload. Populated
		//     going-forward by Edge's capture.go at emit time; no SQL
		//     backfill — Springfield is a fresh install and no plant
		//     has the pre-feature row shape.
		//   - demand_registry.replenish_uop_threshold is the per-
		//     (loader, payload) trigger value the threshold monitor
		//     compares against. Default 0 = opt-out / legacy bin-count.
		{20, "uop-threshold replenishment: payload_code + replenish_uop_threshold",
			v20UOPThresholdReplenishment,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "lineside_buckets", "payload_code") &&
					schema.ColumnExists(q, "demand_registry", "replenish_uop_threshold")
			}},

		// v21 (Round-3 Obs 8, 2026-05-21): replace lineside_buckets.node_id
		// with core_node_name. The pre-fix BIGINT node_id mixed Edge's
		// process_nodes.id with Core's nodes.id namespace, producing
		// cross-plant attribution bugs (Springfield 6883 stuck-bucket,
		// Hopkinsville Core-only orphan). The TRUNCATE that follows
		// deploy (operator action — see Round-3 SME doc) is what
		// clears the now-orphaned rows; this migration only adjusts
		// the schema shape.
		{21, "lineside_buckets node_id → core_node_name (Round-3 Obs 8)",
			v21LinesideBucketsCoreNodeName,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "lineside_buckets", "core_node_name") &&
					schema.ColumnAbsent(q, "lineside_buckets", "node_id")
			}},
		// v22 ties dedup state to a bin's load-lifecycle. Pre-fix the
		// inventory_delta_dedup PK was (station, scope_kind, scope_key),
		// which made the dedup row outlive any single load of a bin. A
		// stale Edge seq counter (deploy reset, restore from backup,
		// cache loss) could then poison the next load's delta stream —
		// observed in the field as "bin uop_remaining stuck at the load
		// value while Edge tile counts down independently". Extending
		// the PK with epoch and bumping bins.delta_epoch at every
		// lifecycle boundary (SetForProduction, ClearForReuseTx) gives
		// each load its own dedup space.
		{22, "bins.delta_epoch + inventory_delta_dedup PK epoch column",
			v22BinDeltaEpoch,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "bins", "delta_epoch") &&
					schema.ColumnExists(q, "inventory_delta_dedup", "epoch")
			}},

		// v23 (complex-order buried-reshuffle scope, v7) added the
		// pending_restocks table for the restore-blockers subsystem. That
		// subsystem is RETIRED — blockers lie now — and v70 drops the table.
		//
		// v23's body still creates the table so the migration history stays
		// intact, but its verify is now ALWAYS-TRUE on purpose: keying it on
		// TableExists would make the self-heal RESURRECT the retired table on
		// every boot after v70 drops it (verify fails → re-run v23 → re-create).
		// A retired table's ABSENCE is the correct state, so v23's application is
		// tracked by schema_migrations alone. The framework must never resurrect a
		// retired table.
		{23, "add pending_restocks table for crash-safe restore listeners (retired at v70)",
			v23PendingRestocks,
			func(schema.Querier) bool { return true }},

		// v24 (post-v7 cleanup) adds the pending_lane_extensions table.
		// Same shape as pending_restocks but for the lane-lock
		// extension listener in expose mode. Persisting the target bin
		// ID at scheduling time replaces the v7-era at-fire-time
		// derivation (walk lane, exclude blockers) — which only worked
		// because of a contextual invariant (lane locked, no
		// unrelated bins) that a future lane-lock refactor could
		// silently break.
		// ── ITS VERIFY IS ALWAYS-TRUE BECAUSE v85 RETIRES ITS TABLE ──────────
		//
		// It used to assert TableExists("pending_lane_extensions"), which is the
		// exact NEGATION of v85's verify. Both are recorded applied, so on EVERY
		// BOOT the self-heal saw each one's post-condition fail and re-ran it:
		// v24 re-created the table, v85 re-dropped it, forever. Observed on the
		// rig at 2026-08-14 11:18:59, two lines in the first three of a run log:
		//
		//   migrations: v24 (...) recorded as applied but post-condition fails — re-running
		//   migrations: v85 (...) recorded as applied but post-condition fails — re-running
		//
		// The END STATE was always right (both are idempotent and v85 runs last),
		// which is why it survived. What it cost is the self-heal's only alarm:
		// "recorded as applied but post-condition fails" is how a genuinely
		// missing migration announces itself, and printing it twice on every
		// healthy boot is how a reader learns to skip that line.
		//
		// v23 is the same shape retired by v70 and was given exactly this
		// treatment, title included. A DROP migration's verify contradicts its
		// CREATE's by construction; the CREATE stops asserting a state it no
		// longer owns.
		{24, "add pending_lane_extensions table for crash-safe lane-hold listeners (retired at v85)",
			v24PendingLaneExtensions,
			func(schema.Querier) bool { return true }},

		// v25 adds nodes.claimed_by — the store dual of bins.claimed_by — so a
		// destination slot can be atomically claimed at dispatch (Hopkinsville
		// #115/#117: two complex orders dispatching into the same supermarket
		// slot). MUST be a real versioned migration, not folded into the v6
		// legacy block: every node read selects n.claimed_by, so a DB missing the
		// column fails ALL node queries (no nodes on Core/Edge). The verify gate
		// makes the self-heal re-run it on any DB where the column is absent.
		{25, "add nodes.claimed_by slot claim (store dual of bins.claimed_by)",
			v25SlotClaiming,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "nodes", "claimed_by") }},

		// v26 adds orders.sibling_order_uuid — the Core mirror of Edge's
		// orders.sibling_order_id. The two legs of a two-robot swap arrive as
		// independent ComplexOrderRequests, and the second one carries the
		// first's UUID in SiblingOrderUUID; that field is the whole pairing
		// mechanism. (This used to say Edge sends a "TypeOrderSiblingLink"
		// message — no such wire type has ever existed.) Stored as the edge
		// UUID, not a resolved id FK, so arrival order doesn't matter.
		{26, "add sibling_order_uuid column to orders",
			v26OrderSiblingUUID,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "sibling_order_uuid") }},

		// v27 adds the dashboards table — saved floor-display definitions
		// for the wall-display platform (task board + three kinds since). A
		// row is a named, station-scoped view of Core's live data, served
		// chromeless at /wall-display/{id}?kiosk=1. Pure presentation config;
		// it owns no operational state, so there is no data to backfill.
		//
		// The TABLE is still `dashboards` after the round-5 page rename, and
		// deliberately: it matches the /api/.../dashboards namespace and the
		// Go type, and renaming it would leave those three disagreeing for a
		// name nobody reads off a screen.
		{27, "add dashboards table for the floor display platform",
			v27Dashboards,
			func(q schema.Querier) bool { return schema.TableExists(q, "dashboards") }},

		// v28 promotes bin_uop_audit to the first-class inventory event log
		// (inventory refactor §16 PR 2): node_id / station / detail JSONB +
		// a (op, applied_at) index for op-filtered timelines (the footprint
		// velocity query, §16 PR 1). Additive — existing rows get NULLs.
		{28, "enrich the bin UOP ledger with node_id/station/detail + (op, applied_at) index",
			v28BinUOPAuditEnrich,
			func(q schema.Querier) bool { return binUOPLedgerColumnExists(q, "node_id") }},

		// v29 adds the per-mission robot-alarm snapshot column for the
		// failure-Pareto enrichment (Q-026). Additive; populated when a mission
		// ends FAILED (write side is the remaining Q-026 ingestion).
		{29, "add mission_telemetry.robot_alarms_json for the failure-Pareto robot-alarm snapshot (Q-026)",
			v29MissionRobotAlarms,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "mission_telemetry", "robot_alarms_json") }},

		// v30 adds cell_config — the operator-defined grouping of production
		// Processes into named cells for the /missions Cells D section and the
		// /heartbeat kiosk (Phase E, Q-025). A cell groups one primary Process
		// plus optional sub-Processes; process ids match cell_part_events.process_id
		// (the Process grain the PLC counters tick at — NOT process nodes, which
		// are the bin path). No seed data: plant cells are configured via
		// /admin/cells after deploy.
		{30, "add cell_config for operator-defined production-cell grouping (Q-025, Phase E)",
			v30CellConfig,
			func(q schema.Querier) bool { return schema.TableExists(q, "cell_config") }},
		{31, "add payloads.robot_group for SEER robot-dispatch group selection",
			v31PayloadRobotGroup,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "payloads", "robot_group") }},

		// v32 adds downtime_events + downtime_event_dedup for persisted downtime
		// start/end events (G9). Partitioned monthly by started_at (same pattern
		// as cell_part_events). Replaces derived-only gap analysis with explicit
		// persisted events for OEE availability dashboards. (Authored as v31 on the
		// sim branch; renumbered to v32 when local-dev-env rebased onto main, which
		// carries payloads.robot_group as v31.)
		{32, "add downtime_events for persisted downtime start/end events (G9)",
			v32DowntimeEvents,
			func(q schema.Querier) bool { return schema.TableExists(q, "downtime_events") }},
		{33, "add edge_cells for the auto-derived cell catalog (Q-034)",
			v33EdgeCells,
			func(q schema.Querier) bool { return schema.TableExists(q, "edge_cells") }},
		// v34: Core-owned bin-loader aggregate. The loader's identity +
		// per-position/per-payload replenishment config move from Edge
		// style_node_claims to Core. These tables back the Core-owned loader read
		// path — the aggregate the Edge syncs from and resolves loaders against.
		// UNIQUE(position_node_id) is THE invariant — one payload per home
		// position, one loader per node — making the SLN_002 misconfiguration
		// unrepresentable. min_stock/uop_threshold default 0 (no silent floor; the
		// magic-2 default was removed). No UNIQUE on (loader_id, payload_code) for
		// homes: same payload on two home positions is legitimate (D1, allow+warn).
		//
		// buffer_dest was meant to model the overflow area (SME Q4). It is RETIRED
		// and DROPPED by v91 in the same release the readers went; this CREATE is
		// history and still names it, because a database migrating up from v34
		// creates the column here and loses it there.
		{34, "add bin-loader aggregate (bin_loaders/homes/payloads) for the Core-owned loader cutover",
			v34BinLoaderAggregate,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "bin_loaders") &&
					schema.TableExists(q, "bin_loader_homes") &&
					schema.TableExists(q, "bin_loader_payloads")
			}},
		// v35: per-position ordering for dedicated_positions loaders. The
		// Nodes-page grid-drag editor lets an operator drag position nodes into a
		// loader and reorder them; sort_order persists that sequence (the physical
		// position order) so it survives reload and can drive future layout UI.
		// Additive, default 0 — existing homes keep their implicit
		// position_node_id order until first reordered.
		{35, "add sort_order to bin_loader_homes for drag-reorder of dedicated positions",
			v35LoaderHomeSortOrder,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loader_homes", "sort_order") }},
		// v36: archived_at for loader SOFT-delete (step 7). DeleteLoader will set this
		// instead of cascading the loader + its homes/payloads away, so the stamped
		// bin_uop_audit history survives a retired loader. Additive, NULL = active.
		{36, "add bin_loaders.archived_at for loader soft-delete",
			v36LoaderArchivedAt,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loaders", "archived_at") }},
		// v37: loader_id on bin_uop_audit — the resolved loader surrogate stamped at
		// EVENT time so loads (set_for_production) and unloads (release-family ops) group
		// per loader. PLAIN value column, NO REFERENCES / NO cascade: archiving or
		// deleting a loader must NOT destroy its audit history, and a node later
		// reassigned to a different loader keeps each event's historical attribution.
		{37, "add the bin UOP ledger's loader_id (non-cascading) for per-loader load/unload analytics",
			v37BinUOPAuditLoaderID,
			func(q schema.Querier) bool { return binUOPLedgerColumnExists(q, "loader_id") }},
		// v38: loader_id on demand_registry — the loader IDENTITY behind a binding, set
		// from the aggregate at re-derive time (the step-4 cutover). The threshold
		// monitor mints LoaderKey="loader:<id>" from it onto the signal so the Edge
		// resolves the loader by its token instead of core_node_name (which doubles as
		// identity+member today). NULL for legacy ClaimSync-populated rows. Plain value
		// (no FK — the registry is rebuilt full-state per station, not cascaded).
		{38, "add demand_registry.loader_id for the loader-identity cutover",
			v38DemandRegistryLoaderID,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "demand_registry", "loader_id") }},
		// v39: drop bin_loaders.core_node_name (+ its UNIQUE(core_node_name, role)).
		// The loader's identity is its surrogate id (minted onto the wire as the
		// loader_key token); every delivery target is an explicit member node
		// (windows/positions, FK'd to nodes). So the loader no longer borrows the
		// universal node id, and the synthetic anchor string a multi-window loader had
		// to invent is gone. Postgres drops the dependent UNIQUE with the column. The
		// aggregate is rebuilt by seeddev, so there is no data to keep.
		{39, "drop bin_loaders.core_node_name + its UNIQUE (loader identity is the surrogate id)",
			v39DropLoaderCoreNodeName,
			func(q schema.Querier) bool { return schema.ColumnAbsent(q, "bin_loaders", "core_node_name") }},
		// v40: rename the replenishment enum value auto→threshold (role-aware) + swap the
		// CHECK. Once the legacy bin-count floor is retired, "auto" only ever meant
		// threshold-driven, so the model is operator|threshold. Conversion is role-aware:
		// a produce auto loader is threshold (UOP threshold replenishment); a consume auto loader
		// (the AutoPush drain) becomes operator — consume's single mode is the window-queue
		// drain, there is no consume threshold mode. min_stock columns are left dormant.
		{40, "loader replenishment auto→threshold (role-aware) + CHECK (operator,threshold)",
			v40LoaderReplenishmentThreshold,
			v40CheckAllowsThreshold},
		// v41: home_kind discriminator on bin_loader_homes. A dedicated loader's
		// member is either a payload-pinned/unassigned HOME position or a
		// kept-partial BUFFER slot. Before this a buffer was an overloaded
		// blank-payload row — indistinguishable from an unpinned home (the D4
		// foot-gun). Additive, DEFAULT 'home' so every existing row is a home
		// (intentional buffers don't exist in prod config yet); buffers are
		// written explicitly. CHECK pins the domain.
		{41, "add home_kind to bin_loader_homes (home|buffer discriminator)",
			v41LoaderHomeKind,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loader_homes", "home_kind") }},
		// v42: dormant reservations table for the plan/apply → reservation-sourcing
		// refactor (Phase 1). Created empty and unused in Phase 0 so that Phase 1 can
		// land the write path without a flag day: the table exists on all environments
		// before any production code writes to it.
		{42, "create reservations table (dormant; Phase-1 reservation-sourcing seam)",
			v42Reservations,
			func(q schema.Querier) bool { return schema.TableExists(q, "reservations") }},
		// v43: partial unique index on reservations(bin_id) that makes Acquire
		// exactly-one-winner. Without this the Phase-1 reserve-then-confirm flow
		// has no DB-level enforcement: two concurrent Acquires on the same bin
		// could both insert pending rows and both think they won the race.
		// WHERE state IN ('pending','confirmed') leaves cancelled/expired rows
		// outside the constraint so a bin freed by Expire or Release can be
		// immediately re-reserved without violating the index.
		{43, "add uq_reservations_bin_active partial unique index (Phase-1 race gate)",
			v43ReservationsBinActiveIndex,
			func(q schema.Querier) bool {
				return schema.IndexExists(q, "uq_reservations_bin_active")
			}},
		// v44: reservation resource_kind (bin|slot|mouth) + node_id target + per-kind
		// partial unique indexes — the slot-reservation substrate. Additive and
		// dormant (bin path keeps working via the 'bin' DEFAULT); folds the schema
		// riders (state CHECK, expires_at nullable, reason column dropped). The
		// resource_kind column is the self-heal marker.
		{44, "reservations resource_kind + node_id + per-kind indexes (slot substrate)",
			v44ReservationsSlotKind,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "reservations", "resource_kind") }},

		// v45 adds orders.source_intent — the order-builder Stage-4 data home for
		// the sourcing reads that used to branch on OrderType (retrieve_empty's
		// empty-carrier intent, move's node-local sourcing, the empty-payload
		// guard). Backfills existing rows from order_type so in-flight orders keep
		// the right intent across the deploy window.
		{45, "add orders.source_intent (order-builder sourcing data home)",
			v45OrderSourceIntent,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "source_intent") }},

		// v46 adds orders.coordinated — the dispatch-provenance discriminator
		// (whether an order carries an Edge-authored multi-leg plan). It REPLACES
		// IsCoordinated's StepsJSON != "" heuristic, which becomes unsound once F1
		// persists simple plans to steps_json. Stamped at Core intake going forward;
		// backfilled from steps_json so in-flight orders keep today's exact
		// classification across the deploy window (no order changes routing).
		{46, "add orders.coordinated (dispatch-provenance discriminator)",
			v46OrderCoordinated,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "coordinated") }},

		// v47 adds orders.remaining_uop — the operator's declared release-correction
		// count, carried from intake to the single claim point. The claim moves from
		// intake to the scanner, and the scanner has no envelope; a move's
		// manifest-sync count (CreateMoveOrderWithUOP → OrderRequest.RemainingUOP)
		// therefore rides on the order row so the scanner can seed the same atomic
		// claim+sync. NULLABLE with no default: NULL is the "no sync" semantic (plain
		// claim), matching the *int nil the claim path already understands. No
		// backfill — in-flight orders already claimed at intake, so a NULL is exactly
		// right for them. Bridge column: retires when F2 carries the count in the plan.
		{47, "add orders.remaining_uop (operator release-correction count for the moved claim)",
			v47OrderRemainingUOP,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "remaining_uop") }},

		// v48 adds the structured companions to orders.queue_reason: queue_code
		// (the operator-visible category, one of protocol.QueueCode) and
		// queue_cause (the engineer-only call-site tag). queue_reason keeps
		// carrying the generated sentence — zero display regression — and the
		// two new columns let the floor/analytics GROUP BY the code instead of
		// parsing prose. Both NULLABLE with no default: NULL = a pre-schema row
		// (no backfill); a cleared reason writes NULL on both. Cause never
		// leaves Core.
		{48, "add orders.queue_code + queue_cause (structured queue-reason companions)",
			v48OrderQueueCodeCause,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "orders", "queue_code") &&
					schema.ColumnExists(q, "orders", "queue_cause")
			}},

		// v49 creates the Core mirror for the plant-claims feed (Edge → Core
		// subject plant.claims). process_styles holds the styles a process can
		// run; style_claims holds the sourceability subset of each style's node
		// claims (node, role, swap_mode, payload, capacity, reorder). Both are
		// REPLACED per-process on every message, so a periodic full snapshot
		// rebuilds late joiners (no Kafka compaction). The dirty index the
		// recompute reads is built in code from the cache, not stored.
		{49, "create process_styles + style_claims mirror for plant-claims feed",
			v49PlantClaimsMirror,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "process_styles") &&
					schema.TableExists(q, "style_claims")
			}},

		// v50 adds the advanced load sequence surface: a nullable
		// advanced_load_sequence NAME on payloads (the switch — empty/NULL =
		// today's single load block, byte-identical) and the load_sequences
		// registry (sequence name → ordered binTask-name list). The registry is
		// editable data, not constants: a plant names its RDS-side binTask keys
		// differently, so the task list lives in a table. Seeded with one row
		// (Child cart interlock → the four-name sequence from the evidence doc).
		{50, "add payloads.advanced_load_sequence + load_sequences registry",
			v50AdvancedLoadSequence,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "payloads", "advanced_load_sequence") &&
					schema.TableExists(q, "load_sequences")
			}},
		// NUMBERING COLLISION — RESOLVED 2026-07-30. Kept as a record, not a warning.
		//
		// v51 is taken HERE, on main. The lane campaign (refactor-phase1) also
		// carried a v51 and a v52 — the reservations mode column and the
		// pending_restocks drop. When that branch was transplanted onto main those
		// two were renumbered to v69 and v70 (NOT to v52/v53 as the original note
		// predicted: main had run on to v68 by then). Both now sit at the tail of
		// this list.
		//
		// Why it mattered: the list is keyed by integer, so two v51s would not
		// conflict at compile time. The second would silently never run against a
		// database that had already recorded 51, and the schema would diverge
		// per-plant depending on which build reached it first.
		//
		// The standing rule this leaves behind: a migration number is claimed the
		// moment it lands on main. A long-lived branch must renumber to the tail
		// at transplant time, and no-resurrect tests pin the retired numbers.
		{51, "add process_styles.is_active (running style from the plant-claims feed)",
			v51ProcessStyleActive,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "process_styles", "is_active")
			}},
		// v52: edge_lineside_reports, the Edge's periodic per-consuming-node
		// lineside on-hand, its OWN table (NOT bins). Built as a shadow, it
		// decided replenishment from 2026-07-24 and is a checksum Core compares
		// on ingest since 2026-09-23 (v127 gives it the carrier).
		//
		// NUMBERING: v52 was claimed HERE on branch monitor-collapse-r1, and the
		// lane campaign's competing v52 (the pending_restocks drop) was renumbered
		// to v70 at transplant, 2026-07-30 — see the resolved collision note above
		// v51. This migration is a pure additive CREATE TABLE with no dependency on
		// any constraint, so it would have renumbered trivially had it been the one
		// to move; it did not have to.
		{52, "add edge_lineside_reports (the Edge's per-seat lineside report)",
			v52EdgeLinesideReports,
			func(q schema.Querier) bool { return schema.TableExists(q, "edge_lineside_reports") }},
		{53, "backfill mission_telemetry.robot_id from orders (was written blank)",
			v53BackfillTelemetryRobotID, nil},
		{54, "backfill mission_events.robot_id from orders (the other half of 53)",
			v54BackfillMissionEventRobotID, nil},
		{55, "order_history += code, actor, ref (the reason, typed, pointing at what it concerns)",
			v55OrderHistoryReasonColumns,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "order_history", "ref") }},
		{56, "sourceability_events — persist the verdict changes the monitor already computes",
			v56SourceabilityEvents,
			func(q schema.Querier) bool { return schema.TableExists(q, "sourceability_events") }},
		{57, "rename legacy downtime_events partitions to the aligned form",
			v57RenameDowntimePartitions, nil},
		// FOUND BY TestSchemaConvergesAcrossVintages, and the first thing it
		// found. A database installed before 2026-05-21 carries
		// DEFAULT '' on lineside_buckets.core_node_name; one installed after
		// does not, because the baseline CREATE TABLE declares the column
		// without one.
		//
		// The default was never intent — v21's own comment says it exists "so
		// existing orphaned rows don't break the column add", which is a
		// mechanical requirement of ADD COLUMN NOT NULL on a populated table.
		// It then stayed forever.
		//
		// It matters because '' is the UNKNOWN value for this column and the
		// table has UNIQUE (station, core_node_name, pair_key, style_id,
		// part_number). At a plant, an insert that omitted the node would
		// silently write '' and collide unrelated nodes' buckets; on a fresh
		// install the same insert errors. Every insert site supplies the
		// column, so dropping the default takes nothing away.
		{58, "drop lineside_buckets.core_node_name's DEFAULT (converge aged DBs with fresh)",
			v58DropLinesideCoreNodeNameDefault,
			func(q schema.Querier) bool { return !columnHasDefault(q, "lineside_buckets", "core_node_name") }},
		// The demand grain. demand_origins is Core's history of every episode;
		// orders gains the link back to the demand it served.
		//
		// The verify checks the LAST thing this migration creates, not the
		// first. Everything here runs in one transaction (protocol/migrate's
		// runOne), so a partial apply is not reachable — but a post-condition
		// that passes while the tail is missing would be a self-heal that
		// never heals, and which end it checks costs nothing to get right.
		{59, "demand_origins + orders.origin_id/origin_class (the demand grain)",
			v59DemandOrigins,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "demand_origins") &&
					schema.ColumnExists(q, "orders", "origin_class")
			}},
		// WHICH MECHANISM CLOSED IT. The reconciling sweep deliberately uses the
		// SAME close_reason codes as the notification paths, so the surface does
		// not grow a second vocabulary for the same facts about the plant. The
		// cost of that choice is that a silent failure of every notification
		// path looks identical to a healthy system — the sweep quietly picks up
		// all the work and every surface stays green. closed_by makes the
		// sweep's share of the work a number somebody can look at.
		//
		// Separate migration rather than an edit to 59: 59 is pushed, and a
		// migration anyone may already have run is not a file you go back and
		// change.
		{60, "demand_origins.closed_by (which mechanism ended the episode)",
			v60DemandOriginClosedBy,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "demand_origins", "closed_by") }},
		// AGING IS A TIMESTAMP, NOT A FOURTH CLASS. origin_class answers HOW
		// DID THIS ORDER RELATE TO A DEMAND — attached, structurally
		// originless, or it should have had an episode and didn't. That is a
		// create-time fact and it is true forever. The reconciling sweep was
		// overwriting it with `orphan_aged`, which leaves the row unable to
		// answer what it was classified as when it was created: a FACT
		// OVERWRITTEN BY A DERIVATION, the uopCache mistake in a fourth
		// costume.
		//
		// It also matches the shape this schema already uses everywhere for
		// exactly this — closed_at beside close_reason, anomaly_at beside the
		// bin: a nullable timestamp NEXT TO the fact, never a state value
		// inside it.
		//
		// AN AGED ORPHAN IS STILL A FINDING. Aging changes which lane it sits
		// in and who is expected to act on it, not whether it is a problem.
		// Never deleted, never auto-attached.
		{61, "orders.orphan_aged_at (aging is a timestamp, not a fourth origin_class)",
			v61OrphanAgedAt,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "orphan_aged_at") }},
		// THE DRAWN NETWORK BECOMES THE DRIVEN NETWORK. A scene edge is a lane
		// the fleet actually drives, and SEER states its shape with two
		// cubic-Bezier handles that shingo discarded at decode. The map drew
		// the chord instead, which at Springfield puts the painted lane up to
		// 1.30 m from the real one (LM10-LM113, a 7.17 m aisle), so robots
		// visibly leave the network as painted, and the route lengths derived
		// from those segments run up to 24% short.
		//
		// FOUR NULLABLE COLUMNS, NOT FOUR ZEROED ONES. The origin is a real
		// coordinate on a plant map; a straight aisle whose handles defaulted
		// to (0,0) would render sweeping tens of metres across the floor. NULL
		// is the only value that means "this lane has no bend", and it must be
		// distinguishable from a bend that happens to pass near (0,0).
		//
		// SINGLE-HOMED HERE, NOT IN THE BASELINE — B9. Nothing indexes these,
		// so they carry none of the claim orders.origin_id has, and an ALTER
		// runs identically on the fresh and aged convergence paths.
		//
		// No backfill. Scene sync deletes and re-inserts every area on each
		// pass, so the handles arrive on the first sync after deploy. Until
		// then every row reads NULL, which renders as today's straight line —
		// the pre-migration behaviour exactly, not a wrong bend.
		{62, "scene_edges control handles (draw the lane the robot drives)",
			v62SceneEdgeControlHandles,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "scene_edges", "ctrl2_y") }},
		// TWO IDENTITY SYSTEMS FOR ONE SET OF PROCESSES, RECONCILED.
		//
		// v59 declared demand_origins.process_id as BIGINT, holding an Edge
		// SQLite row id. The DEPLOYED process_styles.process_id and
		// style_claims.process_id are TEXT, holding the Edge process NAME
		// ("SNF2") — as is PlantClaimsReport.ProcessID on the wire. So Core held
		// two descriptions of the same processes with no query able to put them
		// side by side, which killed two Phase 6 designs outright.
		//
		// FREE NOW, EXPENSIVE LATER, and that is the whole reason it is here.
		// v59 is above every plant's applied version, so no plant has this table
		// and no row is being rewritten anywhere. After the first plant runs v59
		// this stops being a column type and becomes a data migration on live
		// forensic history.
		//
		// A NEW MIGRATION RATHER THAN AN EDIT TO v59, for the reason v60 already
		// records on itself: v59 is pushed, and a migration anyone may already
		// have run is not a file you go back and change. A fresh database
		// therefore creates the column as BIGINT and converts it one step later,
		// which is the same two-step v58 and v61 take.
		{63, "demand_origins.process_id BIGINT -> TEXT (one identity for a process, not two)",
			v63DemandOriginProcessIDText,
			func(q schema.Querier) bool {
				return schema.ColumnType(q, "demand_origins", "process_id") == "text"
			}},
		// THE STATEMENT THAT HANDLES A DUPLICATE EDGE IS THE STATEMENT THAT
		// DESTROYS THE EVIDENCE OF ONE.
		//
		// edge_registry.station_id is UNIQUE and Register's upsert explicitly
		// sets `hostname = excluded.hostname` on conflict. So two Pis configured
		// with the same station id never collide: they take turns owning one
		// row, each register overwriting the other's hostname, and nothing
		// anywhere records that a second machine exists. Today's Edge defaults
		// (namespace `plant-a`, line `line-1`) guarantee that shape on the
		// second Pi, and install-edge.sh writes a config carrying only
		// database_path — so a fresh install cannot come up as anything else.
		//
		// bound_hostname holds the FIRST hostname to register a station and is
		// never reassigned by a register. The conflict_* three record the most
		// recent mismatching claimant, when, and how many there have been.
		//
		// THE BACKFILL IS WHAT MAKES THIS SILENT AT THE PLANTS. Setting
		// bound_hostname = hostname for the existing rows binds each live plant
		// to the box it is already running on, so the first register after
		// deploy matches and nothing fires. A DEFAULT '' with no backfill would
		// instead have the first register CLAIM the lease, which is the same end
		// state one register later — but it would leave a window where a swap
		// during the deploy silently rebound the station, and the whole point is
		// that no rebind is silent.
		//
		// DETECTOR, NOT GATE — deliberately, and the reason is in the signal
		// rather than in caution. A differing hostname is equally the signature
		// of a legitimate box replacement, which Core cannot presently
		// distinguish because it has no enrollment step to ask about. Refusing
		// on it would turn a reimaged Pi into a plant with no Edge.
		{64, "edge_registry bound_hostname + conflict_* (two machines, one station id)",
			v64EdgeRegistryHostnameBinding,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "edge_registry", "bound_hostname") &&
					schema.ColumnExists(q, "edge_registry", "conflict_at")
			}},
		// PREREQUISITE of per-edge identity. `station` is one-valued today, so
		// this merges nothing; it stops being one-valued the moment each edge
		// gets its own id, and then a station-scoped write against a
		// station-blind SUM double-counts physical inventory. See the function
		// comment for why the repo has already made this mistake in this key.
		{65, "lineside_buckets: drop station from the uniqueness key (identity prerequisite)",
			v65LinesideBucketsDropStationFromKey,
			func(q schema.Querier) bool {
				var n int
				if err := q.QueryRow(`
					SELECT count(*) FROM pg_constraint con
					JOIN pg_class rel ON rel.oid = con.conrelid
					WHERE rel.relname = 'lineside_buckets'
					  AND con.contype = 'u'
					  AND pg_get_constraintdef(con.oid) LIKE '%station%'`).Scan(&n); err != nil {
					return false
				}
				return n == 0
			}},
		// EDGE IDENTITY. Backfilling station_uid = station_id is what makes
		// this deployable ahead of the Edge that knows about uids: for one
		// window the uid and the legacy routing string are the same characters,
		// so a legacy Edge's register resolves against the uid key unchanged.
		// See the function comment — the compatibility is in the data, not in a
		// branch, which is why nothing has to be unwound later.
		{66, "edge_registry: station_uid + display_name + binding lease; line_ids retired",
			v66EdgeIdentity,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "edge_registry", "station_uid") &&
					schema.ColumnExists(q, "edge_registry", "bound_at") &&
					schema.ColumnAbsent(q, "edge_registry", "line_ids")
			}},
		{67, "edge_registry.claimed_at — an edge may introduce itself; a human says what it is",
			v67EdgeClaim,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "edge_registry", "claimed_at")
			}},
		{68, "supply_refusals — a person's statement that they cannot supply a call",
			v68SupplyRefusals,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "supply_refusals")
			}},
		// v69 adds the lane-mouth substrate to reservations: a nullable mode tag
		// (inbound|outbound|dig, carried only by mouth rows) + a plain read index
		// on (resource_kind, node_id). Additive and dormant — v44 already made
		// 'mouth' a legal kind with a node_id target and no unique mouth index, so
		// this only supplies the mode column the admission rule reads and the index
		// it reads through. The mode column is the self-heal marker.
		//
		// Carried the number 51 on refactor-phase1 and was renumbered to 69 when
		// that branch was transplanted onto main (2026-07-30) — see the renumber
		// note above v51.
		{69, "add reservations.mode + (resource_kind,node_id) read index (lane-mouth substrate)",
			v69ReservationsMouthMode,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "reservations", "mode") }},

		// v70 retires the restore-blockers subsystem's table. pending_restocks is
		// no code's concern anymore (the subsystem is deleted; blockers lie). DROP
		// IF EXISTS so a fresh DB (which created it at v23) and a deployed DB (which
		// may hold rows) both end without it. Paired with v23's now-always-true
		// verify so the self-heal never resurrects it. The self-heal marker is the
		// table's ABSENCE.
		//
		// Carried the number 52 on refactor-phase1 and was renumbered to 70 when
		// that branch was transplanted onto main (2026-07-30) — see the renumber
		// note above v51.
		{70, "drop pending_restocks (retire the restore-blockers subsystem)",
			v70DropPendingRestocks,
			func(q schema.Querier) bool { return schema.TableAbsent(q, "pending_restocks") }},

		// THE INDEX SPRINGFIELD ALREADY HAS, WRITTEN DOWN.
		//
		// A `\d orders` at Springfield (2026-08-02) returns a UNIQUE index on
		// edge_uuid, partial on `edge_uuid <> ''`. Nothing in this repository
		// creates it: postgres_ddl.go and the schema snapshot both declare a
		// PLAIN index, and no migration touches it. So it was applied by hand,
		// and a fresh install gets a database the plant's schema does not match —
		// the exact drift the DDL constants exist to prevent.
		//
		// PARTIAL, and that is not a stylistic choice. Springfield holds 23 rows
		// with an empty edge_uuid (all of them cancelled store orders from April,
		// from the door that wrote a row before the planner rejected it). A plain
		// unique index would fail outright on those rows. The plant has already
		// proved which form works.
		//
		// Numbered 71 deliberately: the lane campaign on refactor-phase1 runs up
		// to 70, so this cannot collide with it whichever lands first. See the
		// numbering warning above v51.
		{71, "orders.edge_uuid unique (partial) — match the index the plants already run",
			v71OrdersUUIDUnique,
			func(q schema.Querier) bool { return uuidIndexIsUnique(q) }},
		// A DATA migration, not a shape one: no ALTER, so no matching edit in
		// the DDL constants. It moves the value, not the column.
		{72, "core-spot becomes core-operator, in every table that stores it",
			v72StationCoreOperator,
			func(q schema.Querier) bool { return noCoreSpotLeft(q) }},
		// v73 drops the temporary exemption the restore-blockers subsystem needed.
		// That subsystem (and its derived "restore-<parentID>-<binID>" edge_uuid
		// that was parsed back to recover a link) is RETIRED by v70 and the
		// subsystem deletion in this merge. UUID now means UUID for every order:
		// compound children mint a real UUID (dispatch/compound.go), and no live
		// code creates restore names anymore. So the index goes back to the plain
		// not-blank predicate v71 always intended — which is what the schema
		// snapshot and postgres_ddl.go declare. Springfield and Hopkinsville have
		// zero restore history, and a fresh seed cannot regenerate restore rows,
		// so nothing the plants carry collides with a plain unique index. The
		// only databases that ever held duplicate restore names were house-server
		// dev volumes, which dev-reset clears.
		// v73 IS MAIN'S, VERBATIM, AND ITS VERIFY IS RETIRED. Both trees have
		// already recorded a v73 and they are OPPOSITE: main's adds the
		// `restore-%` exemption to idx_orders_uuid, the branch's removed it. A
		// plant ran MAIN's, so 73 has to mean what the plant did — otherwise the
		// branch's post-condition fails against a row that is legitimately there
		// and self-heal drops and rebuilds the index on every boot.
		//
		// The branch's change is not lost; it is v89, at the end, where a change
		// this tree makes belongs. Which is exactly why this verify must be
		// always-true: v89 UNDOES what this one does, so a live post-condition
		// here would be false the moment v89 ran, and the two would take turns
		// re-running forever. Same treatment as v23 (retired at v70) and v24
		// (retired at v85) — see their entries.
		{73, "orders.edge_uuid unique — exempt the restore parent's derived name (retired at v89)",
			v73OrdersUUIDUniqueExemptRestore,
			func(schema.Querier) bool { return true }},
		// v74: whether a shared-window loader spreads its inbound empties across
		// its windows, or funnels them to the first one, becomes a property of the
		// loader instead of a plant-wide Edge config key. DEFAULT FALSE = spread,
		// which is what the Edge flag already resolved to when unset — so every
		// existing loader keeps behaving exactly as it does today. Inert for
		// dedicated loaders: their positions never shared a budget to begin with.
		{74, "add funnel_windows to bin_loaders (per-loader window spreading)",
			v74LoaderFunnelWindows,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loaders", "funnel_windows") }},
		// v75: what carriers a loader wants, and which of them each window can
		// physically take. Two tables because they answer two different
		// questions — see v75LoaderCarrierMix. Both start EMPTY, and empty means
		// exactly today's behaviour: no declared mix, every window takes
		// anything.
		{75, "add the loader carrier mix (per-loader quota, per-window capability)",
			v75LoaderCarrierMix,
			func(q schema.Querier) bool { return schema.TableExists(q, "bin_loader_quotas") }},
		// v76: the second lane hold. A dig's CLAIM on a lane (mode='dig') and a
		// robot's presence INSIDE it are different facts with different
		// lifetimes, and until now there was only one row to carry both. See
		// v76LaneOccupancyKind.
		{76, "allow resource_kind='occupancy' — the in-lane hold, separate from the claim",
			v76LaneOccupancyKind,
			func(q schema.Querier) bool {
				return schema.CheckConstraintAllows(q, "reservations", "reservations_resource_kind_check", "occupancy")
			}},

		// v77–v83: the localization-confidence and scene-versioning program,
		// which landed on main while 76 and 84–89 were unmerged. Ordered here
		// rather than appended because latestMigrationVersion is read off the
		// LAST element rather than the maximum — this list's ORDER is the
		// reported head version, and 89 has to stay last.
		{77, "collect robot localization confidence (samples, low trail, daily roll-ups)",
			v77RobotConfidence,
			func(q schema.Querier) bool { return schema.TableExists(q, "robot_confidence_samples") }},
		// 78, not 76: see the numbering note above v77 — 76 is still held by
		// the unmerged lane-occupancy migration on reshuffling-work.
		{78, "carry the robot's advanced-area membership onto every confidence sample",
			v78ConfidenceAreaIDs,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "robot_confidence_samples", "area_ids") }},
		// 79 is the next free number ON THIS BRANCH (main runs 1-68, 71-75,
		// 77; 78 is the area_ids commit above). It is NOT a number to copy
		// out of a design document: 76 and a SECOND 77 are held by the
		// unmerged reshuffling-work branch, so whoever merges resolves this
		// against whatever actually landed first.
		{79, "carry the robot's map hash and active alarms onto every confidence sample",
			v79ConfidenceMapAndAlarms,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "robot_confidence_samples", "map_md5") }},
		{80, "confidence aggregates key on the physical lane, and keep both populations",
			v80LaneConfidenceDaily,
			func(q schema.Querier) bool { return schema.TableExists(q, "lane_confidence_daily") }},
		{81, "version the scene: a map edit becomes an event with a magnitude",
			v81SceneVersioning,
			func(q schema.Querier) bool { return schema.TableExists(q, "scene_lane_versions") }},
		{82, "the zone roll-up, and a permanent home for the counts with no lane key",
			v82AreaAndPlantDaily,
			func(q schema.Querier) bool { return schema.TableExists(q, "plant_confidence_daily") }},
		{83, "per-lane-per-robot confidence grain, so the map can filter by AMR",
			v83LaneRobotConfidenceDaily,
			func(q schema.Querier) bool { return schema.TableExists(q, "lane_robot_confidence_daily") }},

		// v84 adds orders.open_for_children -- sealedness on a compound parent,
		// carried explicitly rather than derived. NO BACKFILL, and that is a
		// ruling rather than an omission: see v77CompoundSealedness.
		{84, "add orders.open_for_children (compound sealedness, explicit)",
			v77CompoundSealedness,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "open_for_children") }},
		{85, "drop pending_lane_extensions (the expose bridge, deleted with the two-shape ruling)",
			v78DropPendingLaneExtensions,
			func(q schema.Querier) bool { return schema.TableAbsent(q, "pending_lane_extensions") }},

		// v86 makes the junction's stated grain real. "One row per claimed bin"
		// is what UpdateOrderBinDestNode is written against and what binForStep
		// assumes; nothing enforced it, and a retried allocation inserted the same
		// row again on every pass. See v80OrderBinsOneRowPerBin.
		{86, "dedupe order_bins and enforce one row per (order, bin)",
			v80OrderBinsOneRowPerBin,
			func(q schema.Querier) bool {
				// v173 ends one row per (order, bin) on purpose: its shape is this
				// step's post-condition met by its successor.
				return schema.IndexExists(q, "order_bins_order_bin_uniq") || schema.ColumnExists(q, "order_bins", "drop_step")
			}},

		// v87 is a DATA migration, not a shape one: no ALTER, so no matching edit
		// in the DDL constants. It rewrites values inside two columns. See
		// v81EpisodeRoleVocabulary for why it is owed at all.
		{87, "demand_origins: episodes are produce or consume, not supply or evacuate",
			v81EpisodeRoleVocabulary,
			func(q schema.Querier) bool { return noLegSpelledEpisodesLeft(q) }},

		{88, "orders: record when intake chose the destination, for the burial tripwire",
			v82DestinationResolvedAt,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "orders", "destination_resolved_at")
			}},

		// v89 retires the `restore-%` exemption from idx_orders_uuid — the change
		// this branch used to make AS v73, expressed here as its own new version
		// instead of as a second definition of a number both trees have recorded.
		//
		// MUST RUN AFTER v73, which is the thing it undoes — so it stays below it
		// no matter what else arrives.
		{89, "orders.edge_uuid unique — restore exemption retired (back to plain predicate)",
			v89OrdersUUIDPlain,
			func(q schema.Querier) bool { return uuidIndexIsUnique(q) && !uuidIndexExemptsRestore(q) }},

		// v90 installs the maintained-group config surface — two node-keyed set
		// tables, bin_types.length_in, and mtimes on node_properties /
		// node_bin_types. Inert: nothing reads any of it until the maintainer
		// lands. See v90MaintainedGroups.
		//
		// APPEND BELOW THIS, NEVER ABOVE IT. latestMigrationVersion is read off
		// the LAST ELEMENT of this slice rather than the maximum, so a migration
		// inserted above the tail silently walks the reported head backwards. The
		// rule used to be written on v89 as "last in the list"; it is a property
		// of whichever entry is last, so it travels with the tail.
		{90, "maintained-group config: levels + supports tables, bin_types.length_in, modal mtimes",
			v90MaintainedGroups,
			func(q schema.Querier) bool {
				return (kanbanSetsRenamed(q) || (schema.TableExists(q, "node_maintain_levels") &&
					schema.TableExists(q, "node_maintain_supports"))) &&
					schema.ColumnExists(q, "bin_types", "length_in") &&
					schema.ColumnExists(q, "node_properties", "updated_at") &&
					schema.ColumnExists(q, "node_bin_types", "created_at")
			}},

		// v91 removes bin_loaders.buffer_dest, the loader staging group retired
		// in the same release. Nothing has read or written it since; a live
		// census at both plants before the retirement found zero rows carrying a
		// value, so this drops a column that is blank everywhere it exists.
		//
		// THE ROLLBACK COST, stated because it is the reason this was very nearly
		// deferred: a Core binary from before the retirement names buffer_dest in
		// loaderCols, so ListLoaders/GetLoader/GetLoaderByName all fail against a
		// database this has run on — no loader list, no downward sync, no
		// replenishment. Rolling a plant back to its .previous binary after this
		// lands therefore needs the column back first. Recovery is exact and is
		// one statement, because every value was blank:
		//
		//	ALTER TABLE bin_loaders ADD COLUMN buffer_dest TEXT NOT NULL DEFAULT '';
		//
		// The owner accepted that trade knowingly (2026-08-18): roll-forward is
		// the plan, and the manual repair is the fallback if it is ever not.
		{91, "drop bin_loaders.buffer_dest — the retired loader staging group",
			v91DropBufferDest,
			func(q schema.Querier) bool {
				return schema.ColumnAbsent(q, "bin_loaders", "buffer_dest")
			}},

		// v92 drops production_log — the write-only shadow of bin_uop_audit's
		// delta rows since the §14 cutover (2026-06-15). The baseline CREATE and
		// every reader/writer went in the same change (see v92DropProductionLog
		// for the duplication evidence and the self-healing rollback). Deploy
		// note: the DROP takes a brief ACCESS EXCLUSIVE lock on the shared
		// off-box Postgres; the pre-cutover rows (48,237 at SPR, not duplicated
		// anywhere) must be \copy-exported BEFORE this migration reaches a plant.
		{92, "drop production_log — duplicate ledger of bin_uop_audit deltas",
			v92DropProductionLog,
			func(q schema.Querier) bool {
				return schema.TableAbsent(q, "production_log")
			}},

		// v93 installs bin_uop_exception — the permanent exceptions ledger the
		// 2026-08-18 data-model review named as the durable answer to "where
		// are the negatives" (P1, owner decision D2: kept forever). Everything
		// on it used to be derivable only from bin_uop_audit's raw delta rows,
		// which P4's 90-day retention (later in this wave) is about to start
		// deleting; this table is what survives that. See v93BinUOPException
		// for the shape and the backfill.
		{93, "bin_uop_exception — the permanent exceptions ledger (negatives, drops, boundaries)",
			v93BinUOPException,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "bin_uop_exception")
			}},

		// v94 installs bin_uop_delta_daily — the permanent daily roll-up of the
		// raw delta stream (P3, owner decision D3: roll-up growth accepted).
		// ~10 rows/day at current volume. The raw rows it summarizes are the
		// ones P4's 90-day retention deletes; the roll-up is the "how parts
		// moved" answer that outlives them. Backfilled in the same migration
		// from every raw delta row still present. See v94BinUOPDeltaDaily.
		{94, "bin_uop_delta_daily — permanent daily roll-up of the raw delta stream",
			v94BinUOPDeltaDaily,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "bin_uop_delta_daily")
			}},
		{95, "rename bin_uop_audit to bin_uop_ledger — it is the ledger, not the audit",
			v95RenameBinUOPLedger,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "bin_uop_ledger")
			}},
		{96, "bins.anomaly_note — where the robot was when a transit bin was stranded",
			v96BinAnomalyNote,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "bins", "anomaly_note")
			}},
		{97, "orders.key_route / key_task — the claim's SEER routing hints, carried to dispatch",
			v97OrderKeyRoute,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "orders", "key_route")
			}},
		{98, "bin_loaders.changeover_load_directive — whose card a changeover commandeers",
			v98LoaderChangeoverLoadDirective,
			// Trusts the version row: v170 drops this column, and a verify that
			// still asked for it would fail on every boot after v170 and re-run
			// this body, which re-adds it.
			func(schema.Querier) bool { return true }},
		{99, "rename payload_manifest.quantity to parts_per_cycle — the value is already the ratio",
			v99PayloadManifestPartsPerCycle,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "payload_manifest", "parts_per_cycle") &&
					schema.ColumnAbsent(q, "payload_manifest", "quantity")
			}},
		{100, "drop the retired log_cms_transactions node property",
			v100DropLogCMSTransactionsProperty,
			// Through the helper, like every predicate around it. Hand-rolled,
			// this dropped the Scan error — so a query that FAILED left exists
			// false and the predicate returned true, reporting a post-condition
			// it had not checked as holding. The migration would then be
			// recorded as applied without having run.
			func(q schema.Querier) bool {
				return schema.NodePropertyKeyAbsent(q, "log_cms_transactions")
			}},
		{101, "drop cms_transactions.qty_before/qty_after/txn_type — derived values stored beside their source",
			v101DropCMSTransactionDerivedColumns,
			func(q schema.Querier) bool {
				return schema.ColumnAbsent(q, "cms_transactions", "qty_before") &&
					schema.ColumnAbsent(q, "cms_transactions", "qty_after") &&
					schema.ColumnAbsent(q, "cms_transactions", "txn_type")
			}},
		{102, "cms_postings + cms_transactions.posting_id/robot_id/storeroom, legacy rows backfilled to 0",
			v102CMSPostings,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "cms_postings") &&
					schema.ColumnExists(q, "cms_transactions", "posting_id") &&
					schema.ColumnExists(q, "cms_transactions", "robot_id") &&
					schema.ColumnExists(q, "cms_transactions", "storeroom")
			}},
		{103, "drop cms_postings.batch_key and the transaction_id index nothing queries",
			v103DropCMSPostingBatchKey,
			// Through the Absent helpers rather than !ColumnExists: an absence
			// asserted by negating a helper that returns false on error reads a
			// failed query as a satisfied post-condition. See schema.ColumnAbsent.
			func(q schema.Querier) bool {
				return schema.ColumnAbsent(q, "cms_postings", "batch_key") &&
					schema.IndexAbsent(q, "idx_cms_postings_txid")
			}},
		{104, "drop corrections — a table nothing has ever written",
			v104DropCorrections,
			func(q schema.Querier) bool { return schema.TableAbsent(q, "corrections") }},
		{105, "lineside_buckets: one payload_code column, the key and the sum on the same value",
			v105LinesideBucketPayloadCode,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "lineside_buckets", "payload_code") &&
					schema.ColumnAbsent(q, "lineside_buckets", "part_number") &&
					schema.ColumnAbsent(q, "lineside_buckets", "cat_id")
			}},
		{106, "drop demands — a production quota nobody ever set and nothing ever read",
			v106DropDemands,
			func(q schema.Querier) bool { return schema.TableAbsent(q, "demands") }},
		{107, "parts: a part number and its controls cat id on one row, and a manifest line pointing at it",
			v107Parts,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "parts") &&
					schema.ColumnExists(q, "parts", "part_number") &&
					schema.ColumnExists(q, "parts", "catid") &&
					schema.ColumnExists(q, "payload_manifest", "part_id")
			}},
		{108, "correct the manifest: mint the parts, move the cat ids onto them, re-point the lines",
			v108CorrectManifestIdentity,
			// A data migration with no schema post-condition to self-heal
			// against. A verify that re-derived the correction would re-run it
			// on every boot at a plant whose kit lines are legitimately still
			// un-re-pointed. This migration's predicate lives inside its body,
			// where it can refuse the transaction instead of repeating it.
			nil},
		{109, "payload_manifest: one line per part per payload, and no blank part",
			v109ManifestLineConstraints,
			func(q schema.Querier) bool {
				return schema.IndexExists(q, "idx_payload_manifest_payload_part")
			}},

		{110, "edge_registry.timezone — each station's resolved plant display zone, reported over the wire",
			v110EdgeRegistryTimezone,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "edge_registry", "timezone")
			}},

		{111, "cms_transactions.location_node — the concrete node, kept beside the boundary it resolved to",
			v111CMSLocationNode,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "cms_transactions", "location_node_id")
			}},

		{112, "cms_transactions: one movement per (order, bin, node, part, delta) — the ledger cannot book a transfer twice",
			v112CMSMovementUnique,
			func(q schema.Querier) bool {
				return schema.IndexExists(q, "idx_cms_txn_one_movement")
			}},

		// v113 added orders.swap_spared_at for the peer-terminal SPARE. That
		// spare is RETIRED — the pair rule makes a half-dispatched pair
		// unconstructible and the death rule is unconditional — and v114 drops
		// the column.
		//
		// v113's body still adds the column so the migration history stays
		// intact, but its verify is now ALWAYS-TRUE on purpose: keying it on
		// ColumnExists would make the self-heal RESURRECT the retired column on
		// every boot after v114 drops it (verify fails → re-run v113 →
		// re-create). A retired column's ABSENCE is the correct state, so v113's
		// application is tracked by schema_migrations alone. Same shape as v23
		// under v70.
		{113, "orders.swap_spared_at — the spare decision, durable, so it outlives the pass that records it (retired at v114)",
			v113OrdersSwapSparedAt,
			func(schema.Querier) bool { return true }},

		{114, "orders.swap_spared_at — dropped; the spare it recorded no longer exists",
			v114DropOrdersSwapSparedAt,
			func(q schema.Querier) bool {
				// ColumnAbsent, not !ColumnExists: the negation reports the
				// post-condition as HOLDING when the query itself fails, which
				// records a drop as applied without having checked anything.
				return schema.ColumnAbsent(q, "orders", "swap_spared_at")
			}},

		{115, "order_intake_refusals — the pair legs Core refused at intake, so the partner naming one fails with its reason",
			v115OrderIntakeRefusals,
			func(q schema.Querier) bool { return schema.TableExists(q, "order_intake_refusals") }},

		{116, "near-empty robot group — a drained bin may go to a different robot group than a full one, and a carrier may refuse that",
			v116NearEmptyRobotGroup,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "payloads", "near_empty_enabled") &&
					schema.ColumnExists(q, "payloads", "near_empty_robot_group") &&
					schema.ColumnExists(q, "payloads", "near_empty_threshold_pct") &&
					schema.ColumnExists(q, "bin_types", "required_robot_group")
			}},
		{117, "bins.undeclared_carrier_at — the produce door records a finding instead of refusing a load that already happened",
			v117BinsUndeclaredCarrierAt,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "bins", "undeclared_carrier_at")
			}},

		{118, "tte_samples — the per-line time-to-empty the pass already computes, kept so it can be scored against the demand it predicted",
			v118TTESamples,
			func(q schema.Querier) bool { return schema.TableExists(q, "tte_samples") }},

		{119, "bin_uop_ledger.reason + tte_samples.rate_grain — the rate can filter on what the delta was for, and the sample says which grain it used",
			v119LedgerReasonAndSampleGrain,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "bin_uop_ledger", "reason") &&
					schema.ColumnExists(q, "tte_samples", "rate_grain")
			}},

		{120, "lineside_drain_ledger — a lineside drain is consumption at a node from a pile, not a bin event, and it leaves a row of its own",
			v120LinesideDrainLedger,
			func(q schema.Querier) bool { return schema.TableExists(q, "lineside_drain_ledger") }},

		{121, "style_claims legs — the four nodes a claim draws from, ships to and is paired with, so the mirror holds edges and not just nodes",
			v121StyleClaimLegs,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "style_claims", "inbound_source") &&
					schema.ColumnExists(q, "style_claims", "outbound_destination") &&
					schema.ColumnExists(q, "style_claims", "paired_core_node") &&
					schema.ColumnExists(q, "style_claims", "second_paired_core_node")
			}},

		{122, "tte_samples.kind — which kind of demand episode a sample is to be scored against, so a cell's line projection is never read as a loader's",
			v122TTESampleKind,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "tte_samples", "kind") }},

		{123, "bin_loaders.accept_partials — an unloader may say a partly drained carrier is worth the trip, instead of every drain window taking fulls only",
			v123LoaderAcceptPartials,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loaders", "accept_partials") }},

		{124, "bin_types.bare + bin_loaders.bare_bin_type_id — a carrier type that holds no container, and the unloader that leaves its carriers as it",
			v124BareBinType,
			// bin_types.bare only: v136 drops bin_loaders.bare_bin_type_id, and a
			// verify that still asked for it would fail on every boot after v136
			// and re-run this body, which re-adds the dropped column.
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_types", "bare") }},

		{125, "bin_loaders.auto_push — an unloader re-pulls its next full when a window frees, set on the loader Core owns instead of the retired stored claim",
			v125LoaderAutoPush,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loaders", "auto_push") }},

		{126, "inventory_delta_dedup.applied_net + applied_window_end — Core applies a count message's running net minus what it has applied, and can tell a rolled-back Edge from a late message",
			v126DedupAppliedNet,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "inventory_delta_dedup", "applied_net") &&
					schema.ColumnExists(q, "inventory_delta_dedup", "applied_window_end")
			}},

		{127, "edge_lineside_reports carrier columns + bin_uop_exception.bin_id nullable — the lineside report is a per-carrier checksum, and a bucket divergence has no bin",
			v127LinesideReportCarrier,
			// bin_uop_exception.bin_id only: v149 drops the three report columns, and a
			// verify that still asked for them would fail on every boot after v149 and
			// re-run this body, which re-adds them.
			func(q schema.Querier) bool { return schema.ColumnNullable(q, "bin_uop_exception", "bin_id") }},

		{128, "cell_part_events keyed on (cell_id, edge_snapshot_id, recorded_at) — the production tick dedup moves onto the projection, production_tick_dedup and payload_code go, edge_registry keeps each station's tick-feed lag",
			v128ProductionTickKey,
			verifyV128ProductionTickKey},

		{129, "scene_map_versions.confirmed_at — an unchanged map fetch records that the version was confirmed, and the daily floor is measured from it",
			v129MapVersionConfirmedAt,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "scene_map_versions", "confirmed_at")
			}},

		{130, "scene_map_versions: a superseded version keeps its map but not its laser scan — scan_cloud_gz cleared on every superseded row",
			v130SupersededMapScans,
			func(q schema.Querier) bool {
				var n int
				if err := q.QueryRow(`SELECT count(*) FROM scene_map_versions
					WHERE superseded_at IS NOT NULL AND scan_cloud_gz IS NOT NULL`).Scan(&n); err != nil {
					return false
				}
				return n == 0
			}},

		{131, "lineside_buckets is the Edge's pile mirror, fed by levels: keyed (core_node_name, payload_code, state), style and pair gone, re-seeded from the Edge; the drain ledger loses its unread columns",
			v131LinesideBucketLevel,
			verifyV131LinesideBucketLevel},

		{132, "drop demand_origins.used_edge_reports — it recorded whether the Edge-adjusted total decided a fire, and no total but Core's decides",
			v132DropUsedEdgeReports,
			func(q schema.Querier) bool { return schema.ColumnAbsent(q, "demand_origins", "used_edge_reports") }},
		// v133 carries the plant-claims mirror's new column: the claim's quality
		// containment destination (where a contained payload's bins divert
		// instead of the ordinary FG outbound destination). Blank = unconfigured
		// = the divert is inert, so every existing mirrored claim reads as it
		// did before the column existed. Mirror-owned: the handler DELETEs and
		// re-INSERTs a process's rows on every message, so no backfill is needed.
		// (Renumbered twice while parked: 99, then 126, as the team's work
		// claimed each number.)
		{133, "style_claims.containment_destination (quality containment route)",
			v133StyleClaimsContainmentDestination,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "style_claims", "containment_destination") }},

		// v134 is the quality-containment state: the per-payload containment flag
		// (with its own activation audit) and the per-bin hold marker. The flag is
		// what dispatch's divert reads; the marker is what keeps a held bin from
		// being re-sourced or re-released to FG while it waits for its containment
		// move. Both default to "nothing contained", so existing plants read as
		// they always did. (Renumbered the same way: 100, then 127.)
		{134, "quality containment: payload_containment table + bins quality-hold marker",
			v134QualityContainment,
			func(q schema.Querier) bool {
				return schema.TableExists(q, "payload_containment") &&
					schema.ColumnExists(q, "bins", "quality_hold")
			}},

		{135, "bin_loaders.second_stage_loader_id — a two-stage unloader's stage 1 names its stage 2, so the pair is set up and edited as one",
			v135SecondStageLoader,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loaders", "second_stage_loader_id") }},

		{136, "bin_types.bare_of — a bare marker names its carrier and bin_types.bare is derived from it; bin_loaders.bare_bin_type_id dropped; bin_loaders.fed_directly",
			v136BareOf,
			verifyV136BareOf},

		{137, "edge_registry.schema_version — the applied schema_migrations version an edge reports on register, so /edges shows each station's migration state beside Core's own",
			v137EdgeSchemaVersion,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "edge_registry", "schema_version") }},

		// Data only; nil verify — the post-condition is "no row in a status", a
		// table scan, not a cheap schema probe.
		{138, "retire the quality_hold bin STATUS value — any such bin becomes flagged (the bins.quality_hold containment marker is untouched)",
			v138RetireQualityHoldStatus,
			nil},

		{139, "bin_loaders.pulled_directly — a two-stage unloader's stage 2 whose finished carts the process pulls straight off its windows",
			v139LoaderPulledDirectly,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loaders", "pulled_directly") }},

		{140, "orders.recovers_order_id — a return order minted for a bin left on a robot's deck names the cancelled order it recovers",
			v140OrderRecoversOrderID,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "orders", "recovers_order_id") &&
					schema.IndexExists(q, "idx_orders_recovers_order_id")
			}},

		{141, "orders.named_bin_id — a move names the one bin it is for, and lifts nothing once that bin has left its source",
			v141OrderNamedBinID,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "named_bin_id") }},

		// Data only; nil verify — the post-condition is "no row before 1971", a
		// table scan, not a cheap schema probe.
		{142, "mission_telemetry vendor times written as epoch milliseconds are re-read as the epoch seconds the fleet sent",
			v142VendorTimesAreSeconds,
			nil},

		{143, "plant_claims_reports — per process, the station whose plant-claims report the mirror holds and the digest it carried, quoted back on the heartbeat ack",
			v143PlantClaimsReports,
			func(q schema.Querier) bool { return schema.TableExists(q, "plant_claims_reports") }},

		{144, "process_styles.station_id — the station that published a process's claims, so Core can send each Edge only its own sourcing verdicts",
			v144ProcessStation,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "process_styles", "station_id")
			}},

		{145, "orders.station_unaware — a Core-born order its station has no row for, so its station is sent nothing about it",
			v145StationUnaware,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "orders", "station_unaware")
			}},

		{146, "orders.projects_to — the station a Core-born order's delivered and picked_up notices go to, or nobody",
			v146ProjectsTo,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "orders", "projects_to")
			}},

		{147, "orders.plan — the planner's pick at birth, which acquiring reads instead of picking again",
			v147Plan,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "orders", "plan")
			}},

		{148, "orders.status sourcing → queued, with a cause — sourcing is no longer a status an order can be in",
			v148SourcingToQueued,
			func(q schema.Querier) bool {
				var n int
				if err := q.QueryRow(`SELECT COUNT(*) FROM orders WHERE status = 'sourcing'`).Scan(&n); err != nil {
					return false
				}
				return n == 0
			}},

		{149, "drop edge_lineside_reports' six carrier and count columns — Core compares the lineside report on the wire, and nothing reads them back",
			v149DropLinesideReportColumns,
			func(q schema.Querier) bool {
				for _, c := range linesideReportDroppedColumnsV149 {
					if !schema.ColumnAbsent(q, "edge_lineside_reports", c) {
						return false
					}
				}
				return true
			}},

		{150, "bin_placement_seq — the placement stamp a landing carries, so a seat refuses a landing not newer than the one it last bound",
			v150BinPlacementSeq,
			func(q schema.Querier) bool {
				var n int
				if err := q.QueryRow(`SELECT COUNT(*) FROM pg_class WHERE relkind = 'S' AND relname = 'bin_placement_seq'`).Scan(&n); err != nil {
					return false
				}
				return n == 1
			}},

		{151, "bins.lifted_at — when a streamed carrier's generation ended at a lift, the T a late window is judged against",
			v151BinLiftedAt,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "bins", "lifted_at")
			}},

		{152, "process_positions — the seats a process binds at that no claim names (loader windows and homes, FG drains), so a landing there is addressed to its station",
			v152ProcessPositions,
			func(q schema.Querier) bool { return schema.TableExists(q, "process_positions") }},
		{153, "demand_origins.opened_at nullable — a forecast is the record before its demand opens, and it has no opened_at",
			v153DemandOpenedAtNullable,
			func(q schema.Querier) bool {
				var nullable string
				if err := q.QueryRow(`SELECT is_nullable FROM information_schema.columns
					WHERE table_name = 'demand_origins' AND column_name = 'opened_at'`).Scan(&nullable); err != nil {
					return false
				}
				return nullable == "YES"
			}},
		{154, "edge_registry.clock_offset_ms — each edge's clock offset as its last heartbeat implied it",
			v154EdgeClockOffset,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "edge_registry", "clock_offset_ms")
			}},
		{155, "demand_origins plan, plan_verdict, need_at, predicted_need_at, provenance — the forecaster's record of a place before its demand opens",
			v155DemandForecastPlan,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "demand_origins", "provenance")
			}},

		{156, "nodes.display_name - the name a person reads, editable on the Nodes page. The node's own name is the FLEET's identity (scenesync matches the fleet's location set by name and deletes a physical node the scene does not carry), so the cosmetic rename rides a column of its own; empty renders the node's name as always. (Renumbered 144 -> 156: the team's Lane H/Lane 0 batches claimed 144 through 155 while this was parked.)",
			v156NodeDisplayName,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "nodes", "display_name") }},

		{157, "bin_loaders.board_hides_idle, board_shows_all_parts - how the station's Edge board draws, as settings of their own; both used to follow replenishment = operator",
			v157LoaderBoardSettings,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "bin_loaders", "board_hides_idle") &&
					schema.ColumnExists(q, "bin_loaders", "board_shows_all_parts")
			}},

		{158, "cleaning_mission_setup, cleaning_missions, cleaning_opt_outs, robot_hours, robot_alarm_onsets, robot_lidar_hours - the air-knife cleaning loop's setup and record, and the robot poll kept as one row per robot per hour",
			v158CleaningAndRobotHours,
			func(q schema.Querier) bool {
				all := true
				for _, t := range v158Tables {
					all = all && schema.TableExists(q, t)
				}
				return all
			}},

		{159, "style_claims.partial_destination - where a claim's carrier goes when it leaves the line unfinished (a node or a group), to wait and be called back; blank = where a full goes",
			v159StyleClaimsPartialDestination,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "style_claims", "partial_destination") }},

		{160, "bins.held_since - when an unfinished carrier entered a partial home of its own part (an arrival there, or a count declared there); the order a refill calls partials back in. NULL anywhere else",
			v160BinsHeldSince,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bins", "held_since") }},

		{161, "tote numbers — payloads.tote_layers and uop_per_tote, bin_types.totes_per_layer, bins.totes_on_cart, and node_maintain_layer_levels",
			v161ToteNumbers,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "payloads", "tote_layers") &&
					schema.ColumnExists(q, "payloads", "uop_per_tote") &&
					schema.ColumnExists(q, "bin_types", "totes_per_layer") &&
					schema.ColumnExists(q, "bins", "totes_on_cart") &&
					(kanbanSetsRenamed(q) || schema.TableExists(q, "node_maintain_layer_levels"))
			}},
		{162, "bins.last_lift_at — when a robot last lifted the bin, every lift, never cleared: the vacate fact's floor",
			v162BinLastLiftAt,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bins", "last_lift_at") }},
		{163, "inbox.reply_outbox_id — the outbox row that answered a processed ask, so a repeat of the ask is answered by re-sending it",
			v163InboxReplyOutboxID,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "inbox", "reply_outbox_id") }},
		{164, "node_maintain_layer_levels.layers may be 0 — a maintained group's tops & bottoms row, a cap of its own",
			v164TopsAndBottomsRow,
			func(q schema.Querier) bool {
				return schema.CheckConstraintAllows(q, "kanban_layer_levels", "kanban_layer_levels_layers_check", ">= 0") ||
					schema.CheckConstraintAllows(q, "node_maintain_layer_levels",
						"node_maintain_layer_levels_layers_check", ">= 0")
			}},
		{165, "bin_loaders.drains_empty, drains_tops_bottoms, drains_leftover, drains_unverified - the part-less carts an unloader pulls from its inbound source beside its fulls, one box per carrier state; all off",
			v165LoaderDrainStates,
			func(q schema.Querier) bool {
				all := true
				for _, c := range v165DrainColumns {
					all = all && schema.ColumnExists(q, "bin_loaders", c)
				}
				return all
			}},
		{166, "orders.want - the height an empty is wanted at, as its asker stated it on the wire (protocol.OrderRequest.Want); blank states none",
			v166OrderWant,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "want") }},
		{167, "orders.steps_done - how many steps of the order's plan the fleet has finished, by position; the route strip reads where the robot is from it",
			v167OrderStepsDone,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "steps_done") }},
		{168, "a two-stage unloader's stage 2 is produce - stage 1 takes a bin off, stage 2 puts one on",
			v168StageTwoProduces,
			func(q schema.Querier) bool {
				var left bool
				err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM bin_loaders WHERE role <> 'produce'
					AND id IN (SELECT second_stage_loader_id FROM bin_loaders WHERE second_stage_loader_id IS NOT NULL))`).Scan(&left)
				return err == nil && !left
			}},
		{169, "kanbans - one row per kanban with its settings as columns; levels, supports and layer wants hang off it; sources; the parent and property-key indexes",
			v169Kanbans,
			v169Done},
		{170, "drop bin_loaders.changeover_load_directive - no card ever read it, its one reader was an attribution choice on the Edge",
			v170DropChangeoverLoadDirective,
			func(q schema.Querier) bool {
				return schema.ColumnAbsent(q, "bin_loaders", "changeover_load_directive")
			}},
		{171, "an episode a kanban keeper opened has kind kanban - demand_origins.kind rewritten from its old word",
			v171KanbanEpisodeKind,
			func(q schema.Querier) bool {
				var left bool
				err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM demand_origins WHERE kind = 'maintain')`).Scan(&left)
				return err == nil && !left
			}},
		{172, "carrier_families and bin_types.family_id; kanban_families; open kanban episode keys by id", v172Families, v172Done},
		{173, "order_bins: an order's carts, one row per lift (pick_step, drop_step), for every order that carries a cart, kept after it ends; the census lists what the walk cannot place",
			v173OrderCarts,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "order_bins", "drop_step") && schema.IndexExists(q, "order_bins_by_bin")
			}},
		{174, "drop orders.bin_id and the junction's node copies (order_bins action, node_name, dest_node): an order's carts are its rows, where they happen is its plan's",
			v174DropOneCartColumns,
			func(q schema.Querier) bool {
				return schema.ColumnAbsent(q, "orders", "bin_id") && schema.ColumnAbsent(q, "order_bins", "dest_node") &&
					schema.ColumnAbsent(q, "order_bins", "node_name") && schema.ColumnAbsent(q, "order_bins", "action")
			}},
		{175, "bins.lifted_from_node_id - the node a streamed carrier was lifted from, written with lifted_at: a late draw is booked there",
			v175BinLiftedFromNode,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bins", "lifted_from_node_id") }},
		{176, "bin_loaders.no_clear_partials - a dedicated loader whose board never offers Clear partials and whose home clear is refused; false, as every loader is",
			v176LoaderNoClearPartials,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loaders", "no_clear_partials") }},
		{177, "a removed lane's depths: a physical node directly under a group stands at depth 1, one with no parent has none",
			v177DepthOnlyInLanes,
			func(q schema.Querier) bool {
				var left bool
				err := q.QueryRow(`SELECT EXISTS (` + v177OffLaneDepths + `)`).Scan(&left)
				return err == nil && !left
			}},
		{178, "bin_loaders.edge_station_uid - the station uid of the Edge that works the loader; blank on every existing loader, and blank means no Edge picked",
			v178LoaderEdgeStationUID,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "bin_loaders", "edge_station_uid") }},
		{179, "orders.block_actions - what each block Core sent was, by block id, NULL on every order sent before it; load_sequences.lift_at - which of a sequence's names lifts",
			v179BlockRecord,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "orders", "block_actions") && schema.ColumnExists(q, "load_sequences", "lift_at")
			}},
		{180, "carrier_families.lift_bintask, wait_bintask - the RDS binTask key a family's lift sends, and its wait in front of a lift; blank on every family, and blank sends the default",
			v180CarrierFamilyKeys,
			func(q schema.Querier) bool {
				return schema.ColumnExists(q, "carrier_families", "lift_bintask") &&
					schema.ColumnExists(q, "carrier_families", "wait_bintask")
			}},
		{181, "orders.version - one counter per order, bumped with every write the station is told (status, robot, wait); 1 on every existing order",
			v181OrderVersion,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "version") }},
		{182, "orders.asked_vendor_order_id - the fleet order Core is asking the fleet to create for this order, for as long as it asks; blank on every existing order",
			v182OrderAskedVendorOrderID,
			func(q schema.Querier) bool { return schema.ColumnExists(q, "orders", "asked_vendor_order_id") }},
		{183, "orders_dispatched_names_its_job - a `dispatched` order names its fleet job (vendor_order_id); NOT VALID: the rows already breaking it are counted and logged, not rewritten",
			v183DispatchedNamesItsJob,
			func(q schema.Querier) bool {
				return schema.ConstraintExists(q, "orders", "orders_dispatched_names_its_job")
			}},
		{184, "robot_deviceconfig_pulls - one append-only row per robot per Device Config pull: params (the flattened matrix rows) and config (the sanitized whole model), plus the pull-time model_md5 for provenance",
			v184DeviceConfigPulls,
			func(q schema.Querier) bool { return schema.TableExists(q, "robot_deviceconfig_pulls") }},
		{185, "robot_globalparams_pulls - ONE row per robot, the LATEST pull only (owner ruling 2026-12-11: a verification tool keeps no pull history; a pull replaces the robot's row): params (the FULL flattened set, not just modified ones — default drift is only visible if every value is kept) and the pull-time sha256 of the raw response for provenance. Amended pre-merge — v185 never deployed, so the latest-only shape is folded into it rather than grown into a later migration",
			v185GlobalParamsPulls,
			func(q schema.Querier) bool { return schema.TableExists(q, "robot_globalparams_pulls") }},
		{186, "robot_deviceconfig_pulls latest-only - the same 2026-12-11 ruling applied to v184's DEPLOYED table (live on the plant boxes since 2026-11-20, so it takes a real migration, not an amend): prune each vehicle's older pull rows, pin one row per robot with a unique index (the store's upsert target), drop the now-dead vehicle_time index",
			v186DeviceConfigPullsLatestOnly,
			func(q schema.Querier) bool { return schema.IndexExists(q, "idx_robot_deviceconfig_pulls_vehicle") }},
	}
}

// v183DispatchedNamesItsJob adds the rule that `dispatched` means the fleet has
// the job: a `dispatched` row names it in vendor_order_id. `dispatched` is
// written once, by the fleet's yes, with the vendor id (orders.FleetYesTx), so
// no write since v182 breaks it. Rows written before, by a hand that wrote
// `dispatched` before asking and died or was refused before the id, may: they
// are counted and logged by id, and left as they are, because nothing says
// which side of the fleet's answer each is on. The rule is added NOT VALID, so
// it holds every new write and does not reject the rows it found. ROLLBACK is
// the previous binary plus DROP CONSTRAINT. Pin:
// TestOrderMigration_V183_TheRuleRefusesANewBreakAndKeepsTheOldRows.
func v183DispatchedNamesItsJob(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id FROM orders WHERE status = 'dispatched' AND vendor_order_id = '' ORDER BY id`)
	if err != nil {
		return fmt.Errorf("v183 count dispatched orders naming no job: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("v183 count dispatched orders naming no job: %w", err)
		}
		ids = append(ids, strconv.FormatInt(id, 10))
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("v183 count dispatched orders naming no job: %w", err)
	}
	log.Printf("store: v183 dispatched orders naming no fleet job: %d, left as they are%s", len(ids), v183IDList(ids))
	var present bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_constraint
		WHERE conname = 'orders_dispatched_names_its_job' AND conrelid = 'orders'::regclass)`).Scan(&present); err != nil {
		return fmt.Errorf("v183 read the rule: %w", err)
	}
	if present {
		return nil
	}
	if _, err := tx.Exec(`ALTER TABLE orders ADD CONSTRAINT orders_dispatched_names_its_job
		CHECK (status <> 'dispatched' OR vendor_order_id <> '') NOT VALID`); err != nil {
		return fmt.Errorf("v183 the rule: %w", err)
	}
	return nil
}

// v183IDList renders the ids v183 logs, the first 50.
func v183IDList(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	if len(ids) > 50 {
		return ": " + strings.Join(ids[:50], ", ") + ", ..."
	}
	return ": " + strings.Join(ids, ", ")
}

// v182OrderAskedVendorOrderID adds orders.asked_vendor_order_id: the vendor
// order id Core is asking the fleet to create, written by the order's hand in
// the transaction that takes its holds, and cleared when the fleet answers (the
// yes names the job in vendor_order_id; a no leaves it unnamed). Core-only: it
// is never on the wire. An open ask means the order is spoken for, whatever its
// status says (orders.PreDispatchSQL and its twins). Blank, the default and
// what every existing order reads, is no ask. ROLLBACK is the previous binary
// plus DROP COLUMN. Pin: TestOrderMigration_V182_NoOrderIsAsking.
func v182OrderAskedVendorOrderID(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS asked_vendor_order_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v182 orders.asked_vendor_order_id: %w", err)
	}
	return nil
}

// v181OrderVersion adds orders.version: one counter per order, bumped in the
// same statement as every write Core tells the order's station about (its
// status, its robot, its wait). It rides the status tell, the reconcile
// snapshot and the projection, so the station applies a message only when it
// is newer than the one it last applied, and a late copy cannot move the row
// back. The default is 1, on every existing order and every new one, so a
// version of 0 on the wire can only mean an older Core. ROLLBACK is the
// previous binary plus DROP COLUMN. Pin: TestOrderMigration_V181_EveryOrderStartsAtOne.
func v181OrderVersion(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1`); err != nil {
		return fmt.Errorf("v181 orders.version: %w", err)
	}
	return nil
}

// v180CarrierFamilyKeys adds a carrier family's two RDS binTask keys: the one a
// lift of a cart of the family sends, and the one a wait directly in front of
// that lift at the same node sends (dispatch's carrier keys). Blank on every
// existing family, and blank sends the default (seerrds.BinTaskForAction), so a
// plant sends what it sent until an engineer picks a key on the Bins page.
// ROLLBACK is the previous binary: it reads neither column.
func v180CarrierFamilyKeys(tx *sql.Tx) error {
	for _, s := range []string{
		`ALTER TABLE carrier_families ADD COLUMN IF NOT EXISTS lift_bintask TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE carrier_families ADD COLUMN IF NOT EXISTS wait_bintask TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v180 carrier family keys: %w", err)
		}
	}
	return nil
}

// v184DeviceConfigPulls adds the Device Config tab's pull history: one
// append-only row per robot per pull (v186 later prunes this to the robot's
// latest pull only — the owner's 2026-12-11 no-history ruling). params is the
// flattened leaf set the matrix reads (a tab open never re-parses N × 330 KB
// models); config is the SANITIZED whole model — credential values are
// SHA-256 fingerprints before either column is written, because the live
// #11500 payload of every robot measured carries the ESP32 mesh wifi
// password in the clear (measured 2026-11-19,
// work/deviceconfig-tab-2026-11-19/evidence). model_md5 hashes the RAW bytes
// at pull time, kept as provenance only: measured live, the /robotsStatus
// envelope's model_md5 matches no robot's file, so it is not a staleness
// signal and nothing reads this column for one.
//
// ROLLBACK is the previous binary: it reads no row of this table.
func v184DeviceConfigPulls(tx *sql.Tx) error {
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS robot_deviceconfig_pulls (
			id         BIGSERIAL PRIMARY KEY,
			vehicle_id TEXT NOT NULL,
			pulled_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
			model_md5  TEXT NOT NULL,
			params     JSONB NOT NULL,
			config     JSONB NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_robot_deviceconfig_pulls_vehicle_time
			ON robot_deviceconfig_pulls (vehicle_id, pulled_at DESC)`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v184 deviceconfig pulls: %w", err)
		}
	}
	return nil
}

// v185GlobalParamsPulls is the Global Parameter tab's pull store, the v184
// deviceconfig pattern with the owner's 2026-12-11 retention ruling applied:
// ONE row per robot — the latest pull. A pull REPLACES the robot's previous
// row (the store's upsert targets the unique index below); history is
// deliberately not kept, because the tab is a verification tool and previous
// data serves nothing it renders (Eric: "it is the practice of storing
// unneeded data that I don't want"). params carries the FULL flattened set
// (measured ~552 rows on SJV-SW600, 561 on a divergent firmware) —
// deliberately not reduced to modified-only rows: the project settled on
// storing everything because a parameter that differs between robots only
// through FIRMWARE-DEFAULT drift is at its own default on every robot
// (nobody modified anything) and would create no row at all in a
// modified-only store (global-param-comparison-2026-12-10 SUMMARY, resolved
// #18 — live case FG_ALAWYS_REPLAN). raw_sha256 hashes the response bytes at
// pull time, provenance in v184's model_md5 sense: carried for the record,
// compared by nothing.
//
// v185 never deployed (the branch is unmerged), so the latest-only shape is
// amended INTO v185 rather than added as a later migration; any dev database
// that ran the branch's earlier append-only v185 should be re-created (the
// unique index is what the upsert targets).
//
// ROLLBACK is the previous binary: it reads no row of this table.
func v185GlobalParamsPulls(tx *sql.Tx) error {
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS robot_globalparams_pulls (
				id         BIGSERIAL PRIMARY KEY,
				vehicle_id TEXT NOT NULL,
				pulled_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
				raw_sha256 TEXT NOT NULL,
				params     JSONB NOT NULL
			)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_robot_globalparams_pulls_vehicle
				ON robot_globalparams_pulls (vehicle_id)`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v185 globalparams pulls: %w", err)
		}
	}
	return nil
}

// v186DeviceConfigPullsLatestOnly applies the owner's 2026-12-11 retention
// ruling to the DEVICE CONFIG pull store — v184's table, deployed 2026-11-20
// and live at the plants since, so unlike the globalparams v185 twin this is
// a real migration, not an amend: each robot keeps only its LATEST pull. The
// DELETE prunes the history the live period accumulated (max(id) per vehicle
// = the newest INSERT = the row the tab serves today); the unique index then
// pins one-row-per-robot, which the store's upsert targets; the v184
// vehicle_time index is dropped — with one row per vehicle it is dead weight
// on every write. The v2/v3 between-pull diff the old comments kept history
// for is foreclosed by this ruling: it never shipped, and it is the owner's
// call to re-add retention if it ever does.
//
// ROLLBACK is the previous binary: it reads the same latest row per robot
// this leaves behind. The pruned history rows are not recoverable — that is
// the point.
func v186DeviceConfigPullsLatestOnly(tx *sql.Tx) error {
	for _, s := range []string{
		`DELETE FROM robot_deviceconfig_pulls
			WHERE id NOT IN (SELECT max(id) FROM robot_deviceconfig_pulls GROUP BY vehicle_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_robot_deviceconfig_pulls_vehicle
			ON robot_deviceconfig_pulls (vehicle_id)`,
		`DROP INDEX IF EXISTS idx_robot_deviceconfig_pulls_vehicle_time`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v186 deviceconfig latest-only: %w", err)
		}
	}
	return nil
}

// v179BlockRecord is where Core keeps what each block it sends is, so a block
// that finishes is read from Core's own record and never from its binTask name.
//
//   - orders.block_actions: block id -> protocol action (pickup, dropoff, wait,
//     or "" for a block of no step's kind), written by the create and by each
//     append (dispatch's handover and orders.ClaimAppend). Added NULL, then
//     defaulted to '{}', so every order that exists at the deploy stays NULL: its
//     blocks were sent before the record, and the block subscriber reads them by
//     the old name rule for the order's whole life (engine.legacyBlockAction).
//   - load_sequences.lift_at: the 0-based index of the name in task_names that
//     lifts the cart. Filled here by v179LiftAt, a frozen copy of the rule the
//     block subscriber read a name by; this is the last time a name is read for
//     what it does. The CHECK keeps it inside task_names.
//
// ROLLBACK is the previous binary: it reads neither column. Pin:
// TestBlockRecordMigration_V179_OldOrdersStayNullAndTheSeedLiftsAtItsLoad.
// After a rollback, update again only with no orders on the floor: an order the
// previous binary creates takes the default '{}', so its blocks go out
// unrecorded, and if this binary returns while it is still moving, each of its
// finished blocks lifts, sets down and counts nothing (pinned by
// TestBlockRecord_ABlockTheRecordDoesNotNameOnlyLeavesItsLeg); its carts then
// need a hand correction.
func v179BlockRecord(tx *sql.Tx) error {
	for _, s := range []string{
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS block_actions JSONB`,
		`ALTER TABLE orders ALTER COLUMN block_actions SET DEFAULT '{}'::jsonb`,
		`ALTER TABLE load_sequences ADD COLUMN IF NOT EXISTS lift_at INTEGER`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v179 block record: %w", err)
		}
	}
	rows, err := tx.Query(`SELECT name, task_names FROM load_sequences WHERE lift_at IS NULL ORDER BY name`)
	if err != nil {
		return fmt.Errorf("v179 read load sequences: %w", err)
	}
	type seq struct {
		name   string
		liftAt int
	}
	var fill []seq
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			rows.Close()
			return fmt.Errorf("v179 scan load sequence: %w", err)
		}
		var names []string
		if err := json.Unmarshal([]byte(raw), &names); err != nil {
			rows.Close()
			return fmt.Errorf("v179: load sequence %q has task_names %q, which is not a JSON list of names: "+
				"correct or delete the row (UPDATE load_sequences SET task_names = '[...]' WHERE name = '%s'); "+
				"no payload naming it loads by it today: %w", name, raw, name, err)
		}
		fill = append(fill, seq{name: name, liftAt: v179LiftAt(names)})
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("v179 read load sequences: %w", err)
	}
	for _, s := range fill {
		if _, err := tx.Exec(`UPDATE load_sequences SET lift_at = $2 WHERE name = $1`, s.name, s.liftAt); err != nil {
			return fmt.Errorf("v179 fill lift_at of %q: %w", s.name, err)
		}
	}
	for _, s := range []string{
		`ALTER TABLE load_sequences ALTER COLUMN lift_at SET NOT NULL`,
		`ALTER TABLE load_sequences DROP CONSTRAINT IF EXISTS load_sequences_lift_at_in_task_names`,
		`ALTER TABLE load_sequences ADD CONSTRAINT load_sequences_lift_at_in_task_names
			CHECK (lift_at >= 0 AND lift_at < GREATEST(json_array_length(task_names::json), 1))`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v179 load_sequences.lift_at: %w", err)
		}
	}
	return nil
}

// v179LiftAt is the index of the name that lifts in a load sequence, by the
// rule the block subscriber read every finished block's binTask by before
// orders.block_actions existed, copied here and frozen: the first name holding
// "load" or "pick" and none of "unload", "drop" or "release", ignoring case;
// else the last name. An empty sequence expands to no block, and reads 0.
func v179LiftAt(names []string) int {
	for i, n := range names {
		t := strings.ToLower(n)
		if strings.Contains(t, "unload") || strings.Contains(t, "drop") || strings.Contains(t, "release") {
			continue
		}
		if strings.Contains(t, "load") || strings.Contains(t, "pick") {
			return i
		}
	}
	return max(len(names)-1, 0)
}

// v178LoaderEdgeStationUID adds bin_loaders.edge_station_uid: the Edge that
// works the loader, named by its edge_registry.station_uid (never the display
// name, which a person edits). Blank, the default and what every existing
// loader reads, picks no Edge, so no Edge changes on the deploy. No foreign
// key: blank is not a registry row, and a picked uid is checked against the
// registry when it is picked (LoaderService.checkEdge). ROLLBACK is the
// previous binary plus DROP COLUMN. Pin: TestLoaderMigration_V178_EveryLoaderPicksNoEdge.
func v178LoaderEdgeStationUID(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS edge_station_uid TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v178 bin_loaders.edge_station_uid: %w", err)
	}
	return nil
}

// v177OffLaneWhere is a physical node c holding a depth no lane gives it:
// directly under a group at a depth other than 1, or with no parent at all.
const v177OffLaneWhere = `c.is_synthetic = false AND c.depth IS NOT NULL
	  AND (c.parent_id IS NULL
	       OR (c.depth IS DISTINCT FROM 1
	           AND EXISTS (SELECT 1 FROM nodes p JOIN node_types t ON t.id = p.node_type_id
	                       WHERE p.id = c.parent_id AND t.code = 'NGRP')))`

// v177OffLaneDepths selects those nodes.
const v177OffLaneDepths = `SELECT 1 FROM nodes c WHERE ` + v177OffLaneWhere

// v177DepthOnlyInLanes clears the depths a lane left behind, by the rules the
// node writes hold now: a physical node directly under a group is a flat
// position at depth 1 (nodes.flattenOffLaneSQL), a node with no parent has no
// depth (ClearParent, DeleteGroup). SPR's AMR
// Supermarket kept its lane's 1-9 after the lane went on 2026-06-16, and storage
// ranks a flat group's spots by depth, so the group filled SMN_004 first, then
// SMN_0012, then SMN_0013. Synthetic nodes keep theirs (a LANE's depth ranks
// the lane). ROLLBACK is the previous binary; the old depths are in the
// pre-deploy dump. Pin: TestMigrate_V177_DepthOnlyInLanes.
func v177DepthOnlyInLanes(tx *sql.Tx) error {
	if _, err := tx.Exec(`UPDATE nodes c SET depth = CASE WHEN c.parent_id IS NULL THEN NULL ELSE 1 END, updated_at = NOW()
		WHERE ` + v177OffLaneWhere); err != nil {
		return fmt.Errorf("v177 depth only in lanes: %w", err)
	}
	return nil
}

// v176LoaderNoClearPartials adds bin_loaders.no_clear_partials, the "Clear
// partials" setting stated as its restriction: true, and the station's board
// never asks a driver to pull a home's full so a buffer partial can go home,
// and Core's home clear refuses. FALSE is the default, the Go zero value and
// what a client omitting the field sends, so every loader keeps the clear until
// someone turns it off. ROLLBACK is the previous binary plus DROP COLUMN.
func v176LoaderNoClearPartials(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS no_clear_partials BOOLEAN NOT NULL DEFAULT false`); err != nil {
		return fmt.Errorf("v176 bin_loaders.no_clear_partials: %w", err)
	}
	return nil
}

// v175BinLiftedFromNode adds bins.lifted_from_node_id. The lift of a streamed
// carrier writes it with lifted_at, in the UPDATE that bumps and stamps
// (bins.LiftToTransitTx, +0 statements): the node the carrier stood at as its
// generation ended. The delta applier books a late draw of that generation
// (the E-1 arm) at it, not at the node the bin stands at when the draw arrives.
// NULL on every existing row: a carrier lifted before this migration books its
// late draws where it stands, as before. ON DELETE SET NULL: a deleted node
// leaves no dangling pointer. The baseline DDL declares the same column.
func v175BinLiftedFromNode(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bins ADD COLUMN IF NOT EXISTS lifted_from_node_id BIGINT REFERENCES nodes(id) ON DELETE SET NULL`); err != nil {
		return fmt.Errorf("v175 bins.lifted_from_node_id: %w", err)
	}
	return nil
}

// v171KanbanEpisodeKind rewrites the kind on every episode row, open and closed, so
// one word reads them all: the keeper's open set, the demand pages and the door's asks
// ask for protocol.EpisodeKindKanban. The mnt| episode key prefix stays: a key is an
// identifier, and an open episode has to keep matching the orders that carry it.
// ROLLBACK is the previous binary plus the reverse UPDATE. Pin:
// TestMigrate_V171_TheEpisodeKindIsKanban.
func v171KanbanEpisodeKind(tx *sql.Tx) error {
	if _, err := tx.Exec(`UPDATE demand_origins SET kind = 'kanban' WHERE kind = 'maintain'`); err != nil {
		return fmt.Errorf("v171 demand_origins.kind: %w", err)
	}
	return nil
}

// v170DropChangeoverLoadDirective drops a setting that did not do what it said.
// The page offered "tell this station which carrier to load"; no view, no JSON
// and no script rendered it. Its one reader chose which demand episode an opted-in
// loader's empty request joined, and that request now joins the cell's episode.
// The value is lost, and nothing else read it. ROLLBACK is the previous binary:
// its v98 self-heal re-adds the column at FALSE, so every loader comes back opted
// out. Rolled forward again, this step's own verify drops it.
func v170DropChangeoverLoadDirective(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loaders DROP COLUMN IF EXISTS changeover_load_directive`); err != nil {
		return fmt.Errorf("v170 drop bin_loaders.changeover_load_directive: %w", err)
	}
	return nil
}

// v168StageTwoProduces makes every loader some stage 1 names as its second
// stage a produce loader: a pair is stage 1 taking a bin off and stage 2
// putting one on, whichever side it serves. Accept partials and auto push go
// off with it: both are an unloader's, refused on a produce loader at the
// door, and neither did anything on a stage 2. The Edge reads the stage from
// LoaderInfo.TakesBare, not from the role, so its windows still act as an
// unloader's. AN EDGE PREDATING TakesBare reads a produce loader with no parts
// as malformed and drops it: deploy the Edge with this Core. ROLLBACK is the
// previous binary plus the same UPDATE back to consume.
func v168StageTwoProduces(tx *sql.Tx) error {
	if _, err := tx.Exec(`UPDATE bin_loaders SET role = 'produce', accept_partials = false, auto_push = false
		WHERE role <> 'produce'
		  AND id IN (SELECT second_stage_loader_id FROM bin_loaders WHERE second_stage_loader_id IS NOT NULL)`); err != nil {
		return fmt.Errorf("v168 stage 2 is produce: %w", err)
	}
	return nil
}

// v167OrderStepsDone adds orders.steps_done, the count of the plan's steps the
// fleet has finished: the route strip reads where the robot is from it. The
// block subscriber advances it, one GREATEST update per block that finishes the
// plan's next open step (domain.StepsDoneAfter); nothing else writes it. 0 on
// every existing row, which draws an order in flight as not started until its
// next block. INERT TO AN OLDER BINARY, which never names the column. ROLLBACK
// is the previous binary plus DROP COLUMN steps_done.
//
// Renumbered 164 -> 167: v164 through v166 landed on main while this was on its
// branch.
func v167OrderStepsDone(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS steps_done INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("v167 orders.steps_done: %w", err)
	}
	return nil
}

// v166OrderWant adds orders.want (protocol.Height's spelling: blank for none, a
// decimal for Layers(n), 'tops_bottoms' for TopsAndBottomsOnly): the height an
// empty is wanted at, as the station stated it on its request. Written once,
// at intake, from the wire; every find of the order reads it (dispatch
// FindSource), the scanner's replay included. A stated want is exact: that
// height or wait. Every existing row is blank, which states none, what every
// order before it had (a tops & bottoms pull of the retired type was never
// sent by a plant). INERT TO AN OLDER BINARY, which never names the column.
// ROLLBACK is the previous binary plus DROP COLUMN want.
func v166OrderWant(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS want TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v166 orders.want: %w", err)
	}
	return nil
}

// v165DrainColumns are the four columns v165 adds, in the order the loader
// page draws their boxes; the verify closure checks each one.
var v165DrainColumns = []string{"drains_empty", "drains_tops_bottoms", "drains_leftover", "drains_unverified"}

// v165LoaderDrainStates gives an unloader four boxes, one per part-less
// carrier state it may drain from its inbound source beside its fulls
// (protocol.CarrierState: empty, tops & bottoms, leftover, unverified; a bare
// marker is never drained, it is stage 2's). They are read into one value at
// the row boundary (loaders.DrainStates) and nowhere else; the Edge is not
// told (LoaderInfo does not carry them), because Core's pull is the only
// reader (dispatch.DrainLoader). bin_loaders is migration-created (v34), so
// there is no baseline column to declare. Every existing row reads all four
// off, so nothing drains until a plant ticks a box. ROLLBACK is the previous
// binary plus DROP COLUMN on all four; nothing else reads them.
func v165LoaderDrainStates(tx *sql.Tx) error {
	for _, c := range v165DrainColumns {
		if _, err := tx.Exec(`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS ` + c + ` BOOLEAN NOT NULL DEFAULT false`); err != nil {
			return fmt.Errorf("v165 bin_loaders.%s: %w", c, err)
		}
	}
	return nil
}

// v164TopsAndBottomsRow lets a maintained group want carts at 0 layers: tops &
// bottoms, a tote cart at a known 0 with no part (protocol.CarrierTopsAndBottoms).
// It drops and re-adds node_maintain_layer_levels_layers_check as layers >= 0.
//
// THE ROW AT 0 IS A CAP, the rest are not. A type's tops & bottoms row is its
// own line: the store caps judge a cart at 0 against the row's want, and the
// stack level counts it never (kanban.AtLevel); a group that keeps
// a type and has no row refuses it, and the group's save counts the level plus
// the row against its enabled positions. A row of 1 layer or more is still what
// it was at v161: which heights the group is short of, told to the unloader,
// summed against nothing. The keeper fetches neither: tops & bottoms is made at
// the unloader, and the card asks the crew for it.
func v164TopsAndBottomsRow(tx *sql.Tx) error {
	for _, s := range []string{
		`ALTER TABLE IF EXISTS node_maintain_layer_levels DROP CONSTRAINT IF EXISTS node_maintain_layer_levels_layers_check`,
		`ALTER TABLE IF EXISTS node_maintain_layer_levels ADD CONSTRAINT node_maintain_layer_levels_layers_check CHECK (layers >= 0)`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v164 tops & bottoms row: %w", err)
		}
	}
	return nil
}

// v163InboxReplyOutboxID adds inbox.reply_outbox_id (one-transport, Phase 3):
// for an ask whose repeat must not act twice (a home's clear authors orders),
// Core records on the ask's inbox row the outbox row of its answer, and a
// repeat of the ask re-sends that row (store/messaging ReplayOutbox) instead
// of acting again. NULL on every existing row and on every message that is
// not such an ask. No index: it is read by the inbox's primary key. The
// baseline DDL declares the same column.
func v163InboxReplyOutboxID(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE inbox ADD COLUMN IF NOT EXISTS reply_outbox_id BIGINT`); err != nil {
		return fmt.Errorf("v163 inbox.reply_outbox_id: %w", err)
	}
	return nil
}

// v162BinLastLiftAt adds bins.last_lift_at (held step, STOP 2 ruled
// 2026-10-18). The lift writes it for every bin in the UPDATE it already runs
// (bins.LiftToTransitTx, +0 statements), and nothing else writes it: placement
// and ghost eviction never touch it, so it survives the bin landing elsewhere,
// which is what lets the 60 s floor see a lift the event missed. The vacate
// hold releases on last_lift_at > the stamp's stamped_at AND node_id <> the
// stamp's node (bins.LeftSince). lifted_at keeps its own meaning (a streamed
// generation ended at a lift, cleared at arrival) and its two readers. NULL on
// every existing row: a bin lifted before this migration answers "not lifted"
// until its next lift. The baseline DDL declares the same column. Renumbered
// 157 -> 162: v156 through v160 landed on main while this was on its branch.
func v162BinLastLiftAt(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bins ADD COLUMN IF NOT EXISTS last_lift_at TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("v162 bins.last_lift_at: %w", err)
	}
	return nil
}

// v152ProcessPositions creates the positions mirror (Lane 0 item 6; C2c
// DECISIONS D9, D30; DESIGN-H §4 S1). A loader window or home, or an FG drain,
// is an Edge process_node with no claim, so the claims mirror named no station
// there and a landing or announcement at it with no order station fell to the
// last arm (every Edge). plant.claims now carries the process's Positions;
// plantclaims.ReplaceProcessFromStation replaces these rows with the process's
// others, and plantclaims.ClaimingStationsSQL reads them with the claims. The
// station is the process's process_styles.station_id, not repeated here.
// Indexed by node for the address read.
func v152ProcessPositions(tx *sql.Tx) error {
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS process_positions (
			process_id     TEXT NOT NULL,
			core_node_name TEXT NOT NULL,
			PRIMARY KEY (process_id, core_node_name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_process_positions_node ON process_positions(core_node_name)`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v152 process_positions: %w", err)
		}
	}
	return nil
}

// v153DemandOpenedAtNullable lets demand_origins.opened_at be NULL. The tense
// of a demand record is derived from its two timestamps (store/internal/
// helpers/demand_tense.go): forecast = opened_at NULL and closed_at NULL, open
// = opened_at set and closed_at NULL, settled = closed_at set. A forecast has
// not opened, so it carries no opened_at rather than an invented one that a
// scorer would read as a real opening. Metadata only: no rewrite, no backfill;
// every existing row keeps its opened_at. The partial unique index on
// (episode_key) WHERE closed_at IS NULL is unchanged: one unsettled record per
// key, forecast or open. v152 and v154 are
// Lane 0's. demand_origins is not in the
// baseline DDL (postgres_ddl.go), so only the snapshot changes.
func v153DemandOpenedAtNullable(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE demand_origins ALTER COLUMN opened_at DROP NOT NULL`); err != nil {
		return fmt.Errorf("v153 demand_origins.opened_at nullable: %w", err)
	}
	return nil
}

// v154EdgeClockOffset adds edge_registry.clock_offset_ms: the edge's clock
// minus Core's, from its heartbeat's envelope ts at receipt, written in the
// UPDATE the heartbeat already runs (+0 statements). The lift's time rule
// compares an edge's window time with Core's lift time, so the Edges page
// shows the offset and flags one above the flush window. NULL on every
// existing row until the next heartbeat. The baseline DDL declares the same
// column.
func v154EdgeClockOffset(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS clock_offset_ms BIGINT`); err != nil {
		return fmt.Errorf("v154 edge_registry.clock_offset_ms: %w", err)
	}
	return nil
}

// v155DemandForecastPlan gives the demand record the forecaster's columns (D2,
// DESIGN-D2 §2.2). plan is the planned pick in orders.plan's encoding
// (domain.PlannedPick JSON, ” when none); plan_verdict is ” when the place's
// need is satisfiable, else the planner's cause; need_at is the current
// projection of when the place will need material (NULL: unprojectable);
// predicted_need_at is the first projection, written once when the forecast is
// born and never moved, so the score reads the forecast as it was made;
// provenance names the forecast's writer ('arithmetic', D2's one) and is ”
// on a record the forecaster did not birth, which is how the score tells a
// forecast that opened from a demand that opened unforecast. Additive, defaults on
// every existing row; demand_origins is not in the baseline DDL, so only the
// snapshot changes.
func v155DemandForecastPlan(tx *sql.Tx) error {
	for _, s := range []string{
		`ALTER TABLE demand_origins ADD COLUMN IF NOT EXISTS plan TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE demand_origins ADD COLUMN IF NOT EXISTS plan_verdict TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE demand_origins ADD COLUMN IF NOT EXISTS need_at TIMESTAMPTZ`,
		`ALTER TABLE demand_origins ADD COLUMN IF NOT EXISTS predicted_need_at TIMESTAMPTZ`,
		`ALTER TABLE demand_origins ADD COLUMN IF NOT EXISTS provenance TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v155 demand_origins forecast plan: %w", err)
		}
	}
	return nil
}

// v161ToteNumbers adds the tote numbers. All four columns are nullable and
// NULL is unknown: a plant that sets none of them reads, writes and sends
// exactly what it did before.
//
// Renumbered 156 -> 161: v156 through v160 landed on main while this was on
// its branch.
//
//   - payloads.tote_layers: how many layers of totes a full cart of this
//     payload stands.
//   - payloads.uop_per_tote: the production cycles that fill one tote, in UOP,
//     the unit uop_capacity and the count already speak.
//   - bin_types.totes_per_layer: how many totes one layer of this carrier
//     holds.
//   - bins.totes_on_cart: the totes standing on this cart, filled or empty. 0
//     is a base, a real count; every statement that empties a carrier writes
//     NULL (service/bin_manifest.go).
//
// The CHECKs refuse what no cart can be: a layer, a tote or a layer's totes
// that hold nothing, or a negative count.
//
// The three columns on existing tables follow the schema-constant rule (v151,
// v154): the baseline CREATE TABLE declares the same column for a fresh
// database, and this ALTER gives it to an aged one. None is indexed, so none
// is in migrateAddBaselineColumns.
//
// node_maintain_layer_levels is a new table and is declared HERE ONLY, not in
// the baseline (docs/ground-rules.md, "a new table gets exactly one home";
// migrationOnlyTables names it). One row per (group, carrier type, layers):
// how many carts of that type standing that many layers high the group wants.
// It is communication, not a cap: the cap stays node_maintain_levels, and the
// wants are not summed against it.
func v161ToteNumbers(tx *sql.Tx) error {
	for _, s := range []string{
		`ALTER TABLE payloads ADD COLUMN IF NOT EXISTS tote_layers INTEGER CHECK (tote_layers > 0)`,
		`ALTER TABLE payloads ADD COLUMN IF NOT EXISTS uop_per_tote INTEGER CHECK (uop_per_tote > 0)`,
		`ALTER TABLE bin_types ADD COLUMN IF NOT EXISTS totes_per_layer INTEGER CHECK (totes_per_layer > 0)`,
		`ALTER TABLE bins ADD COLUMN IF NOT EXISTS totes_on_cart INTEGER CHECK (totes_on_cart >= 0)`,
		`CREATE TABLE IF NOT EXISTS node_maintain_layer_levels (
			group_node_id BIGINT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			bin_type_id   BIGINT NOT NULL REFERENCES bin_types(id) ON DELETE CASCADE,
			layers        INTEGER NOT NULL CHECK (layers > 0),
			want          INTEGER NOT NULL CHECK (want >= 0),
			PRIMARY KEY (group_node_id, bin_type_id, layers)
		)`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v161 tote numbers: %w", err)
		}
	}
	return nil
}

// v151BinLiftedAt adds bins.lifted_at (Lane H, DECISIONS D11). The lift of a
// streamed carrier bumps its generation and stamps this in the same UPDATE
// (bins.LiftToTransitTx); the arrival clears it. The delta applier reads it in
// the statement that already reads the generation (readBinScope, +0): a window
// of the generation that ended at the lift applies if it started before it and
// is refused as after_lift if not. NULL on every existing row: no carrier is
// mid-lift under the new rule yet. The baseline DDL declares the same column
// (schema-constant rule).
func v151BinLiftedAt(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bins ADD COLUMN IF NOT EXISTS lifted_at TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("v151 bins.lifted_at: %w", err)
	}
	return nil
}

// v150BinPlacementSeq creates the placement stamp's sequence (Lane H,
// DECISIONS D10). The arrival's own UPDATE takes nextval from it in its
// RETURNING (helpers.PlaceBinTx), so the stamp costs no statement; the landing
// carries it, and the Edge keeps it per seat in placed_seq. The baseline DDL
// creates the same sequence for a fresh database (schema-constant rule).
func v150BinPlacementSeq(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE SEQUENCE IF NOT EXISTS bin_placement_seq`); err != nil {
		return fmt.Errorf("v150 bin_placement_seq: %w", err)
	}
	return nil
}

// v156NodeDisplayName adds nodes.display_name. The empty-string default is the whole
// design: an unset display name renders the node's name, so every existing
// row and every screen reads exactly as it did the moment this lands.
func v156NodeDisplayName(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE nodes ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v156 nodes.display_name: %w", err)
	}
	return nil
}

// v157LoaderBoardSettings gives the Edge board's two display choices columns
// of their own. Both used to follow replenishment: an operator-ordered station
// never hid a card and listed every part it takes, a threshold station hid its
// idle cards and listed only what a running style needs. The backfill writes
// exactly that, so no board changes until someone ticks a box. ROLLBACK is the
// previous binary plus DROP COLUMN on both; nothing else reads them.
func v157LoaderBoardSettings(tx *sql.Tx) error {
	for _, s := range []string{
		`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS board_hides_idle BOOLEAN NOT NULL DEFAULT false`,
		`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS board_shows_all_parts BOOLEAN NOT NULL DEFAULT false`,
		`UPDATE bin_loaders SET board_hides_idle = (replenishment = 'threshold'),
			board_shows_all_parts = (replenishment = 'operator')`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v157 bin_loaders board settings: %w", err)
		}
	}
	return nil
}

// v158Tables are the tables v158 creates, in creation order; the verify closure
// checks each one.
var v158Tables = []string{
	"cleaning_mission_setup", "cleaning_missions", "cleaning_opt_outs",
	"robot_hours", "robot_alarm_onsets", "robot_lidar_hours",
}

// v158CleaningAndRobotHours creates the air-knife cleaning loop's tables and
// the hourly robot record.
//
// cleaning_mission_setup is one row (id = 1): the knife is floor data, set up
// on the Robots page and never in yaml. No row, or no points, and the cleaning
// loop does nothing, which is every plant until someone saves a mission.
// cleaning_missions holds one row per pinned vendor order the loop or a person
// sent; it is the only record of them, because a cleaning order never gets a
// Core orders row (engine/cleaning.go says why). cleaning_opt_outs is a row per
// robot never to clean.
//
// robot_hours and robot_alarm_onsets keep the 2-second robot poll as totals per
// robot per UTC hour, read as plant-local days at read time. Permanent: RDS
// keeps five weeks of alarms and nothing kept the poll at all. robot_lidar_hours
// is one laser frame per parked robot per hour, reduced to a few numbers per
// lidar, pruned at 90 days by its own loop.
//
// ROLLBACK is the previous binary plus DROP TABLE on all six; nothing else
// reads them.
func v158CleaningAndRobotHours(tx *sql.Tx) error {
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS cleaning_mission_setup (
			id          SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
			points      TEXT[] NOT NULL,
			frequency   INTERVAL NOT NULL,
			active_from TIME NOT NULL,
			active_to   TIME NOT NULL,
			min_battery SMALLINT NOT NULL DEFAULT 25,
			updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`CREATE TABLE IF NOT EXISTS cleaning_missions (
			id              BIGSERIAL PRIMARY KEY,
			vehicle_id      TEXT NOT NULL,
			vendor_order_id TEXT NOT NULL,
			state           TEXT NOT NULL,
			reason          TEXT NOT NULL,
			dispatched_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
			finished_at     TIMESTAMPTZ
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cleaning_missions_vehicle_time
			ON cleaning_missions (vehicle_id, dispatched_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_cleaning_missions_time ON cleaning_missions (dispatched_at)`,
		`CREATE TABLE IF NOT EXISTS cleaning_opt_outs (
			vehicle_id TEXT PRIMARY KEY
		)`,
		`CREATE TABLE IF NOT EXISTS robot_hours (
			hour          TIMESTAMPTZ NOT NULL,
			vehicle_id    TEXT NOT NULL,
			connected_s   INTEGER NOT NULL DEFAULT 0,
			charging_s    INTEGER NOT NULL DEFAULT 0,
			blocked_s     INTEGER NOT NULL DEFAULT 0,
			metres        DOUBLE PRECISION NOT NULL DEFAULT 0,
			charge_starts INTEGER NOT NULL DEFAULT 0,
			battery_min   DOUBLE PRECISION,
			lift_count    INTEGER,
			PRIMARY KEY (hour, vehicle_id)
		)`,
		`CREATE TABLE IF NOT EXISTS robot_alarm_onsets (
			hour       TIMESTAMPTZ NOT NULL,
			vehicle_id TEXT NOT NULL,
			code       INTEGER NOT NULL,
			onsets     INTEGER NOT NULL,
			first_at   TIMESTAMPTZ NOT NULL,
			PRIMARY KEY (hour, vehicle_id, code)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_robot_alarm_onsets_code_hour ON robot_alarm_onsets (code, hour)`,
		`CREATE TABLE IF NOT EXISTS robot_lidar_hours (
			hour           TIMESTAMPTZ NOT NULL,
			vehicle_id     TEXT NOT NULL,
			lidar          TEXT NOT NULL,
			station        TEXT NOT NULL,
			use_for_loc    BOOLEAN NOT NULL,
			beams          INTEGER NOT NULL,
			valid          INTEGER NOT NULL,
			rssi_med_valid DOUBLE PRECISION,
			rssi_p25_valid DOUBLE PRECISION,
			rssi_p75_valid DOUBLE PRECISION,
			near_valid     INTEGER NOT NULL,
			PRIMARY KEY (hour, vehicle_id, lidar)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_robot_lidar_hours_hour ON robot_lidar_hours (hour)`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v158 cleaning and robot hours: %w", err)
		}
	}
	return nil
}

// LinesideBucketsUniqueConstraintV131 is the uniqueness constraint v131 puts on
// lineside_buckets: one row per (core_node_name, payload_code, state), the
// Edge's pile identity.
const LinesideBucketsUniqueConstraintV131 = "lineside_buckets_node_payload_state_key"

// v131BucketDivergenceClosedReason is what v131 writes into the detail of every
// bucket report_divergence episode it closes.
const v131BucketDivergenceClosedReason = "pile mirror re-seeded from the Edge by the level change (v131)"

// verifyV131LinesideBucketLevel checks v131's shape: state present, style and
// pair gone, the new key in place, and the drain ledger's four columns gone.
func verifyV131LinesideBucketLevel(q schema.Querier) bool {
	if !schema.ColumnExists(q, "lineside_buckets", "state") ||
		!schema.ColumnAbsent(q, "lineside_buckets", "style_id") ||
		!schema.ColumnAbsent(q, "lineside_buckets", "pair_key") {
		return false
	}
	for _, c := range []string{"station", "pair_key", "style_id", "reason"} {
		if !schema.ColumnAbsent(q, "lineside_drain_ledger", c) {
			return false
		}
	}
	var n int
	if err := q.QueryRow(`SELECT count(*) FROM pg_constraint WHERE conname = $1`,
		LinesideBucketsUniqueConstraintV131).Scan(&n); err != nil {
		return false
	}
	return n == 1
}

// v131LinesideBucketLevel reshapes Core's lineside pile mirror for the level
// wire (protocol.LinesideBucketLevel), which replaced the delta.
//
// THE EDGE IS THE PILE'S ONLY WRITER, AND ITS IDENTITY IS (node, payload,
// state). Core's key carried pair_key and style_id as well, while the Edge
// re-stamped a pile's style on every capture, so one Edge pile became two Core
// rows: the old style's quantity orphaned and the new style's drains refused
// ("reduction for non-existent bucket"), both pushing Core high. Core now keeps
// the row the Edge sends, keyed as the Edge keys it, with state a column
// ('active' counts on-hand; 'stranded' is a count anomaly left at a cutover).
//
// THE TABLE IS TRUNCATED, NOT CONVERTED. Its rows are the drifted delta sums
// this change exists to replace, and nothing in them says which are real. The
// Edge re-sends every pile's level at boot, which re-seeds the mirror exactly.
// Until the Edge that sends levels is deployed, Core counts no piles: on-hand
// reads bins only for that window.
//
// THE "bucket" DEDUP ROWS GO. They ordered the retired delta's scope; the
// level orders under its own scope kind ("bucket_level").
//
// lineside_drain_ledger LOSES station, pair_key, style_id and reason. No reader
// ever read the first three, and reason was the constant 'consume_drain': the
// level's Drained is the only thing written there now.
//
// OPEN bucket report_divergence EPISODES CLOSE, with the reason in their detail
// (closed_reason). Each compared the Edge's pile against the drifted mirror the
// truncate throws away; the re-seeded mirror is compared afresh by the next
// report, which opens a new episode if the two still disagree.
//
// NO ROLLBACK to the previous build (owner rule 7): it names style_id and
// pair_key in its UPSERT and would fail every bucket apply.
func v131LinesideBucketLevel(tx *sql.Tx) error {
	for _, stmt := range []string{
		`TRUNCATE lineside_buckets`,
		// Dropping style_id takes the old unique constraint and
		// idx_lineside_buckets_node_style with it.
		`ALTER TABLE lineside_buckets DROP COLUMN IF EXISTS style_id, DROP COLUMN IF EXISTS pair_key`,
		`ALTER TABLE lineside_buckets ADD COLUMN IF NOT EXISTS state TEXT NOT NULL
			CONSTRAINT lineside_buckets_state_check CHECK (state IN ('active', 'stranded'))`,
		fmt.Sprintf(`DO $$
		BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = '%[1]s') THEN
				ALTER TABLE lineside_buckets
					ADD CONSTRAINT %[1]s UNIQUE (core_node_name, payload_code, state);
			END IF;
		END $$`, LinesideBucketsUniqueConstraintV131),
		`DELETE FROM inventory_delta_dedup WHERE scope_kind = 'bucket'`,
		`ALTER TABLE lineside_drain_ledger
			DROP COLUMN IF EXISTS station, DROP COLUMN IF EXISTS pair_key,
			DROP COLUMN IF EXISTS style_id, DROP COLUMN IF EXISTS reason`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("v131 lineside bucket level: %w", err)
		}
	}
	res, err := tx.Exec(`UPDATE bin_uop_exception
		SET recovered_at = NOW(),
		    detail = COALESCE(detail, '{}'::jsonb) || jsonb_build_object('closed_reason', $3::text)
		WHERE kind = $1 AND op = $2 AND recovered_at IS NULL`,
		ExcReportDivergence, "bucket", v131BucketDivergenceClosedReason)
	if err != nil {
		return fmt.Errorf("v131 close open bucket divergences: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("migrations: v131 closed %d open bucket report_divergence episode(s): %s",
			n, v131BucketDivergenceClosedReason)
	}
	return nil
}

// v132DropUsedEdgeReports drops demand_origins.used_edge_reports.
//
// It recorded whether a threshold fire decided off the Edge-report-adjusted
// total (R1). Since the seat-count ruling (2026-09-23) every fire decides off
// Core's count, nothing has written it, and nothing reads it. The rows that
// said true predate the ruling and describe a decision rule that no longer
// exists.
//
// ROLLBACK to a pre-v132 binary needs the column back first (BOOLEAN NOT NULL
// DEFAULT false): R1's build names it in its INSERT.
func v132DropUsedEdgeReports(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE demand_origins DROP COLUMN IF EXISTS used_edge_reports`); err != nil {
		return fmt.Errorf("v132 drop demand_origins.used_edge_reports: %w", err)
	}
	return nil
}

// v148SourcingToQueued moves every order still `sourcing` to `queued` (C1; v4
// §2.6: `sourcing` left the order ladder). Orders only: order_history keeps the
// word it recorded, and its rows render through the history-only constant.
//
// `queued` always carries a cause (C1.1.5). A row that names its own keeps it; a
// row with none takes waiting_for_material, which is what `sourcing` meant, and
// the sentence the formatter writes for it — the same translation the Edge makes
// at its door for an old Core's push. Idempotent: a second run finds no
// `sourcing` row and updates nothing.
func v148SourcingToQueued(tx *sql.Tx) error {
	if _, err := tx.Exec(`
		UPDATE orders SET
		  status = 'queued',
		  queue_code = CASE WHEN COALESCE(queue_code, '') = '' THEN 'waiting_for_material' ELSE queue_code END,
		  queue_reason = CASE
		    WHEN COALESCE(queue_reason, '') <> '' THEN queue_reason
		    WHEN COALESCE(payload_code, '') <> '' THEN 'Waiting for material: ' || payload_code
		    ELSE 'Waiting for material' END,
		  updated_at = NOW()
		WHERE status = 'sourcing'`); err != nil {
		return fmt.Errorf("v148 sourcing → queued: %w", err)
	}
	return nil
}

// linesideReportDroppedColumnsV149 are the edge_lineside_reports columns v149
// drops: the carrier and count each report row stated. The report is compared
// on the decoded message (service.CheckReport), so the table never needed them;
// the seat (station, core_node_name, payload_code) and reported_at stay.
var linesideReportDroppedColumnsV149 = []string{"bin_count", "bin_uop", "bucket_qty", "bin_id", "bin_epoch", "flushed_seq"}

// v149DropLinesideReportColumns drops them (row L item 2).
//
// ROLLBACK to a pre-v149 binary needs the six back first (bin_count, bin_uop,
// bucket_qty INTEGER NOT NULL DEFAULT 0; bin_id, bin_epoch, flushed_seq BIGINT
// NULL): its upsert names them, and every report would fail to record.
func v149DropLinesideReportColumns(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE edge_lineside_reports
		DROP COLUMN IF EXISTS bin_count,
		DROP COLUMN IF EXISTS bin_uop,
		DROP COLUMN IF EXISTS bucket_qty,
		DROP COLUMN IF EXISTS bin_id,
		DROP COLUMN IF EXISTS bin_epoch,
		DROP COLUMN IF EXISTS flushed_seq`); err != nil {
		return fmt.Errorf("v149 drop edge_lineside_reports carrier columns: %w", err)
	}
	return nil
}

// v147Plan adds orders.plan (B3's first item, SYNTH F4): the pick a door made
// before its INSERT, as JSON, which acquiring reads in place of a second pick.
// Every existing row is blank, which acquiring reads as "pick", what every
// order before it did.
func v147Plan(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS plan TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v147 orders.plan: %w", err)
	}
	return nil
}

// v146ProjectsTo adds orders.projects_to (the orc's ruling on Stop 1's
// delivery line, 2026-09-26): the station a station-unaware order's material
// notices (order.delivered, bin_picked_up) go to, blank for nobody. Every
// existing row is blank: a station-known row never reads it, and the only
// station-unaware rows are v145 bin moves, which no plant has run.
func v146ProjectsTo(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS projects_to TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v146 orders.projects_to: %w", err)
	}
	return nil
}

// v145StationUnaware adds orders.station_unaware (the orc's Stop 1 ruling,
// 2026-09-26): true for a Core-born order whose station has no row for it,
// which acquiring and the order-channel senders read to send that station
// nothing. Every existing row is false, which is what every order was.
func v145StationUnaware(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS station_unaware BOOLEAN NOT NULL DEFAULT false`); err != nil {
		return fmt.Errorf("v145 orders.station_unaware: %w", err)
	}
	return nil
}

// v144ProcessStation adds process_styles.station_id: the station whose
// plant.claims report last wrote the process's mirror rows (the envelope's
// Src.Station, recorded by plantclaims.ReplaceProcessFromStation).
//
// It is how the sourceability feed addresses each Edge with only its own
// processes' verdicts instead of broadcasting the whole plant to every Pi, where
// the other stations' rows were written and read by nothing (SYNTH §4). A loader
// or unloader process has no PLC cell and so no edge_cells row, which is why the
// catalog could not answer this; every process arrives in plant.claims.
//
// NULLABLE, AND NULL IS THE FALLBACK. A process whose station is unknown — every
// process in the minutes after this migration, until each Edge next publishes
// its claims, and every process an older Edge publishes — keeps going to every
// station, as all of them did before.
func v144ProcessStation(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE process_styles ADD COLUMN IF NOT EXISTS station_id TEXT`); err != nil {
		return fmt.Errorf("v144 process_styles.station_id: %w", err)
	}
	return nil
}

// v129MapVersionConfirmedAt adds scene_map_versions.confirmed_at: when a map
// fetch last found the robot's map identical to that version. The map sync's
// daily floor is measured from the later of it and synced_at, which stays the
// archive time because the diff history reads it.
//
// Without it an unchanged fetch wrote nothing, the floor stayed measured from
// the first archive, and every 5-minute pass after the first day pulled the
// full .smap from a robot: 156 a day at Hopkinsville (16 MB each), 233 at
// Springfield (~9 MB).
//
// ROLLBACK: one nullable column; a pre-v129 binary never reads it.
func v129MapVersionConfirmedAt(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE scene_map_versions
		ADD COLUMN IF NOT EXISTS confirmed_at TIMESTAMPTZ NULL`); err != nil {
		return fmt.Errorf("v129 scene_map_versions.confirmed_at: %w", err)
	}
	return nil
}

// v130SupersededMapScans clears scan_cloud_gz on every superseded map version,
// once. From here ApplyMapSnapshot clears it as it supersedes.
//
// THE RULE (orc ruling, 2026-09-24; the owner may overrule): a superseded
// version keeps its map but not its laser scan. scan_cloud_gz has no reader —
// nothing in Core selects it — and was 90-92% of the table at both plants
// (Hopkinsville 148 of 165 MB of blobs, Springfield 101 of 110 MB). The row,
// body_gz, the diff and the area and reflector links all stay, so no FK is
// touched and the content-hash dedup is unchanged. The current version of each
// map name keeps its scan, and so does a retired name's last open row.
//
// DISK: the cleared TOAST chunks become free space inside the table for later
// rows to reuse; the file shrinks only under a VACUUM FULL, which this does not
// run (it takes an exclusive lock).
//
// ROLLBACK: nothing to undo; a pre-v130 binary never reads the column.
func v130SupersededMapScans(tx *sql.Tx) error {
	if _, err := tx.Exec(`UPDATE scene_map_versions SET scan_cloud_gz = NULL
		WHERE superseded_at IS NOT NULL AND scan_cloud_gz IS NOT NULL`); err != nil {
		return fmt.Errorf("v130 clear superseded map scans: %w", err)
	}
	return nil
}

// verifyV128ProductionTickKey checks all four parts of v128.
func verifyV128ProductionTickKey(q schema.Querier) bool {
	return schema.IndexExists(q, "uq_cell_part_events_tick") &&
		!schema.TableExists(q, "production_tick_dedup") &&
		!schema.ColumnExists(q, "cell_part_events", "payload_code") &&
		schema.ColumnExists(q, "edge_registry", "tick_reported_at") &&
		schema.ColumnExists(q, "edge_registry", "tick_rejected")
}

// v128ProductionTickKey moves the production-tick dedup onto cell_part_events.
//
// THE KEY IS (cell_id, edge_snapshot_id, recorded_at), AS A UNIQUE INDEX ON
// THE PARTITIONED PARENT. It is legal there because it contains the partition
// key, recorded_at — exactly what production_tick_dedup could not have: its key
// was (station, edge_snapshot_id), and Postgres refuses a unique constraint on
// a partitioned table that leaves the partition key out, which is why that
// table was a plain one purged by a daily DELETE. With recorded_at in the key,
// the index is created on every partition, inherited by each new monthly one,
// and dropped with the partition by the existing 90-day retention. The tick
// handlers name it in ON CONFLICT … DO NOTHING RETURNING.
//
// Why recorded_at belongs in the key: the Edge ships from counter_snapshots, so
// a re-send carries the timestamp it stored — a conflict, skipped — while a
// restored Edge that reuses an id writes a new timestamp and is a new tick,
// which (station, edge_snapshot_id) used to drop as a "replay".
//
// REQUIRES POSTGRES 11 OR LATER: unique indexes on partitioned tables, and
// ON CONFLICT against a partitioned table, both arrived in 11. On 10 this
// migration fails and Core does not start. Dev runs 16.
//
// DUPLICATES ARE COLLAPSED FIRST, so the index build cannot stop Core booting
// on a plant database. Today's code cannot write one — production_tick_dedup
// admitted each (station, edge_snapshot_id) once, before the only INSERT, and
// cell_id is the station — but a unique index that fails to build is a Core
// that does not start, so the migration does not rely on it. The lowest id of
// each group is kept. One scan of the table, once.
//
// production_tick_dedup GOES, and so does its daily DELETE. So does
// cell_part_events.payload_code: nothing ever wrote it, and a tick has no single
// payload to write (one stroke fans out to every node scope its style claims).
// Its readers went in the same change. The baseline's copies of both go with
// them (postgres_ddl.go), or schema.Apply would re-create the table on every
// boot and this migration's verify would fail every boot.
//
// edge_registry gains the latest production-tick lag each station reports on
// its heartbeat (pending rows, age of the oldest unsent, when it said so),
// written by the UPDATE the heartbeat already runs, and tick_rejected: ticks
// Core received from the station and could not store, counted only on a
// failed page.
//
// ROLLBACK needs the column back first: an older Core names payload_code in
// its INSERT and SELECT, so re-add it as TEXT NOT NULL with an empty-string
// default.
// Its baseline re-creates production_tick_dedup empty; with the unique index
// still in place a tick that table no longer remembers errors on INSERT (no
// ON CONFLICT there) and is logged, never doubled. Drop
// uq_cell_part_events_tick too for a clean older Core. The edge_registry
// columns are inert to it.
func v128ProductionTickKey(tx *sql.Tx) error {
	for _, stmt := range []string{
		`DELETE FROM cell_part_events WHERE id IN (
			SELECT id FROM (
				SELECT id, row_number() OVER (PARTITION BY cell_id, edge_snapshot_id, recorded_at ORDER BY id) AS rn
				FROM cell_part_events) d
			WHERE d.rn > 1)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_cell_part_events_tick
			ON cell_part_events (cell_id, edge_snapshot_id, recorded_at)`,
		`DROP TABLE IF EXISTS production_tick_dedup`,
		`ALTER TABLE cell_part_events DROP COLUMN IF EXISTS payload_code`,
		`ALTER TABLE edge_registry
			ADD COLUMN IF NOT EXISTS tick_pending              BIGINT,
			ADD COLUMN IF NOT EXISTS tick_oldest_unsent_age_ms BIGINT,
			ADD COLUMN IF NOT EXISTS tick_reported_at          TIMESTAMPTZ,
			ADD COLUMN IF NOT EXISTS tick_rejected             BIGINT NOT NULL DEFAULT 0`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("v128 production tick key: %w", err)
		}
	}
	return nil
}

// v126DedupAppliedNet gives the dedup row the two facts the running net needs
// (SYNTH-round2 §3, S6).
//
// applied_net is the net of the last message Core applied for the scope. Every
// count message now carries its scope's running total, and Core applies that
// total minus applied_net, so a message lost, reordered or muted by the
// last_seq high-water mark is healed by the next one instead of vanishing.
//
// NULL, NOT 0, ON EVERY EXISTING ROW, AND THAT IS THE MIXED-VERSION RULE. A row
// that exists has applied deltas from messages that carried no net, so the
// first net-bearing message on it cannot apply its net (that would re-apply
// everything the row already holds). It applies its delta and anchors
// applied_net to the net it carried. 0 would be a claim that nothing has been
// applied, which is the absent-row case, not this one.
//
// applied_window_end is the Edge-time end of the last applied window. A
// message at or below last_seq whose window ends LATER than that was not sent
// before the applied one: the Edge's counter went backward (restore,
// reinstall), and Core records it instead of skipping it silently.
//
// ROLLBACK: two nullable columns; a pre-v126 binary never reads or writes them.
// Its UPSERT leaves them as they are, and a later v126 binary treats a stale
// applied_net the way it treats one an old Edge left: the next net-bearing
// message re-anchors only if the value is NULL, so a downgrade-then-upgrade
// window can mis-apply by the deltas applied while downgraded. Drop both
// columns (ALTER TABLE ... DROP COLUMN) to roll back cleanly.
func v126DedupAppliedNet(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE inventory_delta_dedup
		ADD COLUMN IF NOT EXISTS applied_net        BIGINT NULL,
		ADD COLUMN IF NOT EXISTS applied_window_end TIMESTAMPTZ NULL`); err != nil {
		return fmt.Errorf("v126 inventory_delta_dedup applied_net: %w", err)
	}
	return nil
}

// v116NearEmptyRobotGroup adds the near-empty relaxation to payload templates
// and the carrier-level refusal to bin types.
//
// A heavy payload is pinned to one robot group for its whole life, so a 600kg
// robot is excluded from a bin that is nearly drained and well inside its
// capacity. These three payload columns let an engineer name a second group
// that applies below a fill threshold; unset (the defaults here) resolves the
// payload's own group exactly as before.
//
// BOTH TABLES IN ONE MIGRATION, deliberately: each migration is its own
// transaction, and these four columns are one feature. Split across two
// versions, a failure between them leaves a half-configured schema in which
// payloads can relax but no carrier can refuse — which is the one combination
// that is unsafe. All four are additive with defaults, so an older binary that
// never reads them is unaffected.
//
// bin_types.required_robot_group is NOT a twin of payloads.robot_group. The
// payload column is the group for a loaded bin; this one is a REFUSAL, read
// only where the bin would otherwise be relaxed. See dispatch/robot_group.go.
func v116NearEmptyRobotGroup(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE payloads
		ADD COLUMN IF NOT EXISTS near_empty_enabled       BOOLEAN NOT NULL DEFAULT false,
		ADD COLUMN IF NOT EXISTS near_empty_robot_group   TEXT    NOT NULL DEFAULT '',
		ADD COLUMN IF NOT EXISTS near_empty_threshold_pct INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("v116 payloads near-empty columns: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE bin_types
		ADD COLUMN IF NOT EXISTS required_robot_group TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v116 bin_types.required_robot_group: %w", err)
	}
	return nil
}

// v117BinsUndeclaredCarrierAt gives the carrier rule somewhere to record a
// finding at the produce door.
//
// THE RULE IS UNCHANGED AND SOURCING IS UNCHANGED. payload_bin_types still
// binds every sourcing reader through helpers.BinSourceableSQL, and the
// operator's Load Payload still refuses. What changed is the PRODUCE door:
// refusing a finalize records a lie, because the parts are already in the bin
// by the time the cell reports it. So the write lands and the bin carries a
// finding (owner, 2026-09-20).
//
// A NULLABLE TIMESTAMP NEXT TO THE FACT, never a state value inside it — the
// shape bins.anomaly_at and orders.orphan_aged_at already use, and the one
// protocol/payloads.go's origin_class comment states as the house rule. The
// payload, the bin type and the declared set are rows already; copying them
// here would be a second, staler answer to a question the schema can answer.
//
// NO BACKFILL, AND THAT IS DELIBERATE. Every column starts NULL, so a plant
// upgrading reports zero findings on day one even where bins in undeclared
// carriers already stand — they are stamped at their next payload write, and
// the census the B5 report asks for is the way to see today's population. A
// backfill computed at migration time would be a number nobody watched arrive,
// on a surface whose whole value is that it is quiet on a good day.
//
// Partial index: the flag is expected to select approximately nothing, which
// is exactly the shape a partial index is for.
//
// ── IT WAS NUMBERED 116 AND IS NOT ANY MORE ───────────────────────────────
//
// This was written on a branch cut from a tree whose head was 115, while main
// had already taken 116 for v116NearEmptyRobotGroup — and Hopkinsville applied
// THAT 116 on 2026-09-15. Left as written, the runner at HK would see version
// 116 already recorded and never create this column; every reader of it would
// fail there, and the self-heal would then re-run whichever of the two the
// binary happened to hold. Renumbered to 117 when the branch met main.
func v117BinsUndeclaredCarrierAt(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE bins ADD COLUMN IF NOT EXISTS undeclared_carrier_at TIMESTAMPTZ`,
		`CREATE INDEX IF NOT EXISTS idx_bins_undeclared_carrier ON bins(id)
			WHERE undeclared_carrier_at IS NOT NULL`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v117 bins.undeclared_carrier_at: %w", err)
		}
	}
	return nil
}

// v118TTESamples keeps the per-line time-to-empty the sourceability pass has
// always computed and always thrown away.
//
// THE NUMBER ALREADY EXISTS. lineTTE projects "at the current rate this line
// runs dry in N seconds" for every claim, every full pass. Today it survives
// only for GREEN/YELLOW styles and only when the yellow tier is enabled — which
// it is at neither plant — so in production the projection is computed for a
// subset and discarded entirely. This table is where it lands instead.
//
// RED ROWS ARE THE POINT, and they are the reason this is a table and not a
// column on the verdict. Compute returns early for a RED style, before the TTE
// block, so the obvious "write what Compute surfaced" would record samples for
// exactly the lines that were already fine — a dataset that looks complete and
// answers the opposite of the question. A line that ran dry is the case the
// forecast has to be scored on, so the sample is taken before the verdict.
//
// tte_seconds IS NULLABLE and that is a fact, not a gap: a line with nothing
// staged, or a payload with no consumption in the rate window, has NO
// projection rather than a projection of zero. ScoreTTE counts those as blind
// spots, which is a finding about coverage and must not be silently imputed.
//
// NO FOREIGN KEYS. A sample is an observation of a moment; a style, node or
// payload later renamed or deleted must not delete the history of what was
// predicted about it, and must not block the delete either.
//
// Retention is 45 days, applied by the writer on each pass rather than by a
// sweep — one DELETE beside the INSERT, on the two-minute cadence that already
// exists. Sized to cover several rate windows plus the slack to notice a bad
// one; the table is traffic, not a ledger, and nothing downstream reads a
// sample older than the window it is scoring.
func v118TTESamples(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tte_samples (
		id             BIGSERIAL PRIMARY KEY,
		computed_at    TIMESTAMPTZ NOT NULL,
		process_id     TEXT NOT NULL,
		style_id       TEXT NOT NULL,
		core_node_name TEXT NOT NULL,
		payload_code   TEXT NOT NULL,
		uop_remaining  INTEGER NOT NULL,
		rate_per_sec   DOUBLE PRECISION NOT NULL,
		tte_seconds    DOUBLE PRECISION,
		style_status   TEXT NOT NULL,
		reorder_point  INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		return fmt.Errorf("v118 tte_samples: %w", err)
	}
	// The scoring join's access path: "the last sample before this episode
	// opened, at this place". Place first, time descending last, so the lookup
	// is one backward index scan per episode.
	if _, err := tx.Exec(`
		CREATE INDEX IF NOT EXISTS idx_tte_samples_place_time
		    ON tte_samples(core_node_name, payload_code, computed_at DESC)`); err != nil {
		return fmt.Errorf("v118 tte_samples place index: %w", err)
	}
	// The cell arm joins on the process, not the node — a cell episode names a
	// process and a payload and no node at all — so it needs its own path or it
	// degrades to a scan of the retention window.
	if _, err := tx.Exec(`
		CREATE INDEX IF NOT EXISTS idx_tte_samples_process_time
		    ON tte_samples(process_id, payload_code, computed_at DESC)`); err != nil {
		return fmt.Errorf("v118 tte_samples process index: %w", err)
	}
	return nil
}

// v119LedgerReasonAndSampleGrain promotes the delta's reason out of the
// metadata JSON into a real column, and records which rate grain a TTE sample
// used. Two additive columns, one feature: the consumption rate's reason
// filter and the sample's grain stamp are the same brief (B7), and each
// migration is its own transaction — a split would leave a window where the
// rate filter ran against a column that did not exist on every database the
// binary visits.
//
// THE REASON ALREADY LIVES IN TWO HOMES and keeps both: metadata JSON is the
// audit record (v94's roll-up reads it there, and the daily job keeps reading
// it there — one release of overlap is cheaper than migrating three readers),
// while the column is what a WHERE clause can see. No index covers a JSON
// path, which is why the rate query had to pool every negative delta — the
// one −200 operator correction set a payload's velocity for a whole window.
//
// THE BACKFILL IS BOUNDED to 7 days deliberately: older rows keep the empty
// default and sit outside every reader's window (the rate looks back 30
// minutes; the roll-up reads metadata, not this column). At the demo plant's
// shape (8 consume nodes × 6 PLC ticks/min) that is on the order of 500k
// rows for the one-time UPDATE, served by the (op, applied_at) index prefix.
//
// rate_grain on tte_samples: 'node' when the projection used the per-node
// rate, 'payload' when it fell back to the plant-wide one. A forecast scored
// without knowing its grain cannot tell a stale plant-wide number from a
// fresh per-node one, and the two need different scrutiny.
//
// ROLLBACK: additive columns with defaults; a pre-v119 binary ignores both
// and every post-v119 reader treats an empty value as unlabelled, so roll
// back with two ALTER TABLE ... DROP COLUMN and nothing else.
func v119LedgerReasonAndSampleGrain(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE bin_uop_ledger ADD COLUMN IF NOT EXISTS reason TEXT NOT NULL DEFAULT ''`,
		`UPDATE bin_uop_ledger
		   SET reason = COALESCE(metadata->>'reason', '')
		 WHERE op = 'bin_uop_delta'
		   AND reason = ''
		   AND metadata IS NOT NULL
		   AND applied_at >= NOW() - interval '7 days'`,
		`ALTER TABLE tte_samples ADD COLUMN IF NOT EXISTS rate_grain TEXT NOT NULL DEFAULT ''`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v119 reason + grain: %w", err)
		}
	}
	return nil
}

// v120LinesideDrainLedger gives the lineside drain its own row shape.
//
// WHY NOT A COLUMN FAMILY ON bin_uop_ledger: bin_id is BIGINT NOT NULL (v17)
// and nine readers scan it into a non-pointer. Relaxing it is a nullable
// column meeting nine non-nullable scans, and it would be bending the bin
// ledger to hold a thing that is not a bin event — a drain is consumption AT
// A NODE FROM A PILE. The bucket row itself is no good either: lineside_buckets
// deletes at qty 0 (Option C), so the drain history vanishes with the bucket,
// which is exactly why the consumption rate had no drain arm to read.
//
// One row per APPLIED consume_drain, written by ApplyLinesideBucketDelta in
// the transaction it already opens. capture_fill and operator_correction
// write nothing here — they are not consumption. reason is stamped as a
// column from day one (v119's lesson, one release early).
//
// Retention: the 45-day sweep that prunes tte_samples also prunes this table
// (pruneTTESamples). The rate window is 30 minutes; 45 days is two months of
// forensic slack.
//
// ROLLBACK: a new table nothing older reads; DROP TABLE and nothing else.
func v120LinesideDrainLedger(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS lineside_drain_ledger (
			id           BIGSERIAL PRIMARY KEY,
			station      TEXT NOT NULL,
			node_id      BIGINT NOT NULL,
			pair_key     TEXT NOT NULL,
			style_id     BIGINT NOT NULL,
			payload_code TEXT NOT NULL,
			before_qty   INT NOT NULL,
			after_qty    INT NOT NULL,
			reason       TEXT NOT NULL,
			applied_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_lineside_drain_ledger_applied_at ON lineside_drain_ledger (applied_at)`,
		`CREATE INDEX IF NOT EXISTS idx_lineside_drain_ledger_node_payload_time
			ON lineside_drain_ledger (node_id, payload_code, applied_at DESC)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v120 lineside drain ledger: %w", err)
		}
	}
	return nil
}

// v124BareBinType adds the half loader's two facts.
//
// bin_types.bare flags a carrier type that holds no container: the label a
// stage-1 unloader's CLEAR stamps on the carrier it leaves behind. No empty
// finder hands a bare carrier out (bins.EmptyCarrierWhere), and stage 2 stamps
// the carrier back (v136's bare_of). bin_loaders.bare_bin_type_id names, per unloader,
// the bare type its blank CLEAR stamps; NULL is every unloader today.
//
// DEFAULT FALSE and NULL: every existing type stays sourceable and every
// existing unloader stamps nothing, so the migration changes no behaviour.
//
// The FK is NO ACTION, the same as bins.bin_type_id, so deleting a bin type a
// loader names is refused by the database. NO INDEX: bin_loaders is
// config-sized, and the code is resolved inside the loader row's own read.
//
// INERT TO AN OLDER BINARY, which never names either column. ROLLBACK is DROP
// COLUMN on both.
// v125LoaderAutoPush adds the per-unloader switch that re-pulls the next full
// when a CLEAR, a PUSH EMPTY or the unloader's own empty-out landing frees a
// window. It lived only on the Edge's stored claim, which is retired for
// Core-owned loaders, and SynthClaim never set it, so at every Core-owned
// unloader the three re-pull gates were always off.
//
// DEFAULT FALSE is that live behaviour at every plant, so nothing changes until
// a plant turns it on. Consume only: the service refuses it on a produce loader.
//
// NO INDEX: it is read off the loader row every loader read already loads.
//
// INERT TO AN OLDER BINARY, which never names the column. ROLLBACK is DROP
// COLUMN.
// v127LinesideReportCarrier gives the lineside report its carrier, and the
// exceptions ledger room for a divergence that has none.
//
// edge_lineside_reports gains the carrier the Edge has bound at the seat
// (bin_id, bin_epoch) and the last delta seq the Edge allocated for it
// (flushed_seq). All three are NULL on a row an Edge that predates them wrote,
// which is how Core knows to compare no carrier for it.
//
// bin_uop_exception.bin_id DROPS NOT NULL. The lineside comparison records its
// findings there as kind report_divergence (seat-count round 1 S2 names this
// table and forbids building another beside it), and one of its five classes —
// a bucket that disagrees with Core's mirror — belongs to a (seat, part), not
// to a bin. Every reader of the table filters on kind and every one of them
// reads a kind that always carries a bin, so none of them meets a NULL; kind
// has no CHECK, so report_divergence needs no DDL.
//
// Both are catalog-only changes: no rewrite, no backfill. INERT TO AN OLDER
// BINARY, which never names the new columns and never writes a NULL bin_id.
// ROLLBACK is the previous build; restoring NOT NULL would first need the
// bucket rows deleted, and nothing requires it.
func v127LinesideReportCarrier(tx *sql.Tx) error {
	for _, stmt := range []string{
		`ALTER TABLE edge_lineside_reports
			ADD COLUMN IF NOT EXISTS bin_id      BIGINT NULL,
			ADD COLUMN IF NOT EXISTS bin_epoch   BIGINT NULL,
			ADD COLUMN IF NOT EXISTS flushed_seq BIGINT NULL`,
		`ALTER TABLE bin_uop_exception ALTER COLUMN bin_id DROP NOT NULL`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("v127 lineside report carrier: %w", err)
		}
	}
	return nil
}

// v136BareOf makes bare a property of the bin type instead of a loader setting.
//
// bin_types.bare_of points a bare marker at its carrier: the marker is the same
// physical cart with no bin on it. UNIQUE, so a carrier has one marker, and the
// FK is NO ACTION like every other bin_types reference. bin_types.bare becomes
// GENERATED ALWAYS AS (bare_of IS NOT NULL) STORED, so every reader of bt.bare
// is unchanged and a bare type can no longer be made by hand — the only writer
// is bins.EnsureBareMarkerTx, called by the stage-1 CLEAR the first time a cart
// type comes through.
//
// THE BACKFILL is today's naming: a bare `<code>-BARE` row whose `<code>` is a
// real type. A bare row that matches no carrier has nothing to point at and
// stops being bare; the report names the pre-deploy query that finds one.
//
// bin_loaders.bare_bin_type_id is DROPPED: the marker derives from each cart's
// own type at CLEAR, so several cart types run through one unloader with
// nothing configured.
//
// Postgres cannot turn a plain column into a generated one, so bare is dropped
// and re-added; nothing indexes or views it. Every step is guarded, so the
// self-heal re-run is a no-op on a converged schema.
//
// bin_loaders.fed_directly (owner ruling 2026-09-25, same migration): the
// loader says it is fed straight from a process rather than leaving its inbound
// source blank by omission. BACKFILLED true where inbound_source is blank — exactly the rows
// that pull nothing today — so no loader's pulling changes; a new loader
// defaults to false. The backfill runs only when this adds the column, so a
// self-heal re-run never overwrites a value a person set since.
//
// ROLLBACK is the previous binary plus DROP COLUMN bare_of and fed_directly,
// re-adding bare as a plain column set from the markers, and re-adding
// bare_bin_type_id (NULL).
func v136BareOf(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_types ADD COLUMN IF NOT EXISTS bare_of BIGINT NULL UNIQUE REFERENCES bin_types(id)`); err != nil {
		return fmt.Errorf("v136 bin_types.bare_of: %w", err)
	}
	if _, err := tx.Exec(`DO $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'bin_types_bare_of_not_self') THEN
			ALTER TABLE bin_types ADD CONSTRAINT bin_types_bare_of_not_self CHECK (bare_of <> id);
		END IF;
	END $$`); err != nil {
		return fmt.Errorf("v136 bin_types.bare_of self check: %w", err)
	}
	var generated string
	if err := tx.QueryRow(`SELECT COALESCE((SELECT is_generated FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'bin_types' AND column_name = 'bare'), '')`).Scan(&generated); err != nil {
		return fmt.Errorf("v136 read bin_types.bare: %w", err)
	}
	if generated != "ALWAYS" {
		for _, stmt := range []string{
			`UPDATE bin_types m SET bare_of = c.id FROM bin_types c
			  WHERE m.bare AND m.bare_of IS NULL AND NOT c.bare AND m.code = c.code || '-BARE'`,
			`ALTER TABLE bin_types DROP COLUMN IF EXISTS bare`,
			`ALTER TABLE bin_types ADD COLUMN bare BOOLEAN NOT NULL GENERATED ALWAYS AS (bare_of IS NOT NULL) STORED`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return fmt.Errorf("v136 bin_types.bare derived: %w", err)
			}
		}
	}
	if _, err := tx.Exec(`ALTER TABLE bin_loaders DROP COLUMN IF EXISTS bare_bin_type_id`); err != nil {
		return fmt.Errorf("v136 drop bin_loaders.bare_bin_type_id: %w", err)
	}
	if !schema.ColumnExists(tx, "bin_loaders", "fed_directly") {
		for _, stmt := range []string{
			`ALTER TABLE bin_loaders ADD COLUMN fed_directly BOOLEAN NOT NULL DEFAULT false`,
			`UPDATE bin_loaders SET fed_directly = (inbound_source = '')`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return fmt.Errorf("v136 bin_loaders.fed_directly: %w", err)
			}
		}
	}
	return nil
}

// verifyV136BareOf checks all four facts: bare_of present, bare generated, the
// loader's bare column gone, and fed_directly present.
func verifyV136BareOf(q schema.Querier) bool {
	if !schema.ColumnExists(q, "bin_types", "bare_of") || !schema.ColumnAbsent(q, "bin_loaders", "bare_bin_type_id") ||
		!schema.ColumnExists(q, "bin_loaders", "fed_directly") {
		return false
	}
	var generated string
	if err := q.QueryRow(`SELECT COALESCE((SELECT is_generated FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'bin_types' AND column_name = 'bare'), '')`).Scan(&generated); err != nil {
		return false
	}
	return generated == "ALWAYS"
}

// v137EdgeSchemaVersion adds edge_registry.schema_version: the applied
// schema_migrations version an edge's register payload reports (see
// protocol.EdgeRegister.SchemaVersion). One home — the registry row, beside
// `version`, where every /edges surface already reads. NULL is the honest
// pre-v137 state (no migration has ever reported it), written only from the
// wire, never by a human; the register statement's unconditional SET makes a
// later register from an older edge overwrite it back to NULL, which is
// correct: the newest fact wins, whatever it is.
func v137EdgeSchemaVersion(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE edge_registry ADD COLUMN IF NOT EXISTS schema_version INTEGER NULL`); err != nil {
		return fmt.Errorf("v137 edge_registry.schema_version: %w", err)
	}
	return nil
}

// v138RetireQualityHoldStatus retires the old quality_hold bin STATUS value.
// Holds are the containment marker now (the bins.quality_hold boolean, v118),
// which never touched bins.status; the status value had no door left that set
// it except the bins-page button removed with this migration. A bin still in it
// becomes flagged: out of flow, visible, and releasable by an operator — the
// same three properties the old status had.
//
// Zero rows at both plants when this was written; it exists for dev and sim
// databases. DATA ONLY — no column, no constraint, and the boolean marker is
// not read or written.
func v138RetireQualityHoldStatus(tx *sql.Tx) error {
	if _, err := tx.Exec(`UPDATE bins SET status='flagged', updated_at=NOW() WHERE status='quality_hold'`); err != nil {
		return fmt.Errorf("v138 retire quality_hold status: %w", err)
	}
	return nil
}

// v139LoaderPulledDirectly adds stage 2's "pulled directly by the process"
// (bin_loaders.pulled_directly). DEFAULT false is every loader's behaviour
// today, so no pair changes shape. ROLLBACK is the previous binary plus DROP
// COLUMN pulled_directly; nothing else reads it.
func v139LoaderPulledDirectly(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS pulled_directly BOOLEAN NOT NULL DEFAULT false`); err != nil {
		return fmt.Errorf("v139 bin_loaders.pulled_directly: %w", err)
	}
	return nil
}

// v140OrderRecoversOrderID adds orders.recovers_order_id: the link from a
// Core-minted return order back to the cancelled order whose bin it recovers.
// When an order is cancelled after its robot has picked the bin up, the bin is
// still on the robot's deck and a new order carries it back; this column is how
// that return names the order it is cleaning up after, so the order page can
// show the pair from either end without matching on bins or timestamps.
//
// NULLABLE, because every other order recovers nothing. REFERENCES orders(id),
// as parent_order_id does: the target is always an existing order row, and no
// production path deletes orders.
//
// THE INDEX IS PARTIAL and serves the reverse lookup ("which return recovers
// order X", GetRecovering). It holds no rows on any plant until the feature
// runs. It lives here and NOT in the baseline DDL: the baseline is applied
// before migrations, so a baseline index over this column would fail on every
// existing database (see schema_index_drift_test.go).
//
// INERT TO AN OLDER BINARY, which never names the column. ROLLBACK is the
// previous binary plus DROP COLUMN recovers_order_id (the index goes with it).
func v140OrderRecoversOrderID(tx *sql.Tx) error {
	for _, stmt := range []string{
		`ALTER TABLE orders ADD COLUMN IF NOT EXISTS recovers_order_id BIGINT NULL REFERENCES orders(id)`,
		`CREATE INDEX IF NOT EXISTS idx_orders_recovers_order_id ON orders (recovers_order_id) WHERE recovers_order_id IS NOT NULL`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("v140 orders.recovers_order_id: %w", err)
		}
	}
	return nil
}

// v141OrderNamedBinID adds orders.named_bin_id: the one bin a move is for, as
// the station that sent it read it on the source node. A keep-staged spare's
// return names the spare, so a return still waiting when another order lifts
// that spare does not carry away the refill that lands after it.
//
// NULLABLE, because every other order names no bin, and the hold and claim
// statements pass any order whose column is NULL. NO FOREIGN KEY: the column
// names a bin the order may never touch, and a bin row deleted under a
// waiting move must read as the bin having left. No index: it is read only by
// the order's own id, in the statements that hold or claim a bin for it.
//
// INERT TO AN OLDER BINARY, which never names the column. ROLLBACK is the
// previous binary plus DROP COLUMN named_bin_id.
func v141OrderNamedBinID(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS named_bin_id BIGINT NULL`); err != nil {
		return fmt.Errorf("v141 orders.named_bin_id: %w", err)
	}
	return nil
}

// v142VendorTimesAreSeconds corrects the vendor stamps engine/wiring_telemetry.go
// wrote before it read the fleet's unit. SEER RDS sends createTime and
// terminalTime as epoch SECONDS; the writer passed them to time.UnixMilli, so a
// 2025 order was stored in January 1970 and vendor_duration_ms held the true
// difference in seconds. The real instant is the stored epoch × 1000.
//
// GUARDED PER COLUMN by < '1971-01-01'. No genuine fleet stamp is that old, and
// a corrected one never is, so a second run finds nothing and a correct row is
// never touched. The SET expressions read the pre-update row: the duration is
// scaled only where both stamps were wrong, which is the only case the writer
// computed one from wrong stamps (it needs both). Pin:
// TestV142_VendorTimesReadAsSeconds.
func v142VendorTimesAreSeconds(tx *sql.Tx) error {
	if _, err := tx.Exec(`
		UPDATE mission_telemetry SET
		  vendor_created = CASE WHEN vendor_created < '1971-01-01'
		      THEN to_timestamp(EXTRACT(EPOCH FROM vendor_created) * 1000) ELSE vendor_created END,
		  vendor_completed = CASE WHEN vendor_completed < '1971-01-01'
		      THEN to_timestamp(EXTRACT(EPOCH FROM vendor_completed) * 1000) ELSE vendor_completed END,
		  vendor_duration_ms = CASE WHEN vendor_created < '1971-01-01' AND vendor_completed < '1971-01-01'
		      THEN vendor_duration_ms * 1000 ELSE vendor_duration_ms END
		WHERE vendor_created < '1971-01-01' OR vendor_completed < '1971-01-01'`); err != nil {
		return fmt.Errorf("v142 vendor times as seconds: %w", err)
	}
	return nil
}

// v143PlantClaimsReports records, per process, which station's plant-claims
// report the mirror last took and the digest that report carried. Keyed on the
// process alone because the mirror is: two stations reporting one process is a
// conflict the handler flags, not two rows. Starts empty; each process gains
// its row with its next report, and a newer Edge asked about a process Core
// has no row for simply re-sends it.
func v143PlantClaimsReports(tx *sql.Tx) error {
	if _, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS plant_claims_reports (
			process_id  TEXT PRIMARY KEY,
			station_id  TEXT NOT NULL,
			digest      TEXT NOT NULL,
			received_at TIMESTAMPTZ NOT NULL
		)`); err != nil {
		return fmt.Errorf("v143 plant_claims_reports: %w", err)
	}
	return nil
}

// v135SecondStageLoader links a two-stage unloader's halves. Nullable and set on
// the stage-1 row only, so every existing loader reads as single-stage.
func v135SecondStageLoader(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS second_stage_loader_id BIGINT NULL REFERENCES bin_loaders(id)`); err != nil {
		return fmt.Errorf("v135 bin_loaders.second_stage_loader_id: %w", err)
	}
	return nil
}

func v125LoaderAutoPush(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS auto_push BOOLEAN NOT NULL DEFAULT false`); err != nil {
		return fmt.Errorf("v125 bin_loaders.auto_push: %w", err)
	}
	return nil
}

func v124BareBinType(tx *sql.Tx) error {
	for _, stmt := range []string{
		`ALTER TABLE bin_types ADD COLUMN IF NOT EXISTS bare BOOLEAN NOT NULL DEFAULT false`,
		`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS bare_bin_type_id BIGINT NULL REFERENCES bin_types(id)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("v124 bare bin type: %w", err)
		}
	}
	return nil
}

// v123LoaderAcceptPartials adds the per-unloader switch that relaxes the
// drain-window rule: a consume loader's windows are fed full carriers only
// (dispatch.requiresFullCarrier) unless the loader sets this.
//
// DEFAULT FALSE, and that is the whole safety argument. Every existing loader
// keeps the full-carrier rule it has today, a produce loader never reads it,
// and a full-record update from a client that omits the field writes the same
// value it read.
//
// NO INDEX: it is read off the loader row the finder already loads by id.
//
// INERT TO AN OLDER BINARY, which never names the column. ROLLBACK is DROP
// COLUMN, and it returns every unloader to fulls-only.
func v123LoaderAcceptPartials(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`ALTER TABLE bin_loaders ADD COLUMN IF NOT EXISTS accept_partials BOOLEAN NOT NULL DEFAULT false`); err != nil {
		return fmt.Errorf("v123 bin_loaders.accept_partials: %w", err)
	}
	return nil
}

// v122TTESampleKind says which kind of demand episode a kept projection is
// meant to be scored against.
//
// WHY A SAMPLE NEEDS TO SAY THIS AT ALL. ScoreTTE has two arms, because the two
// episode kinds identify different places: a threshold episode names a Core
// node, a cell episode names a process. Until now every sample was a cell's, so
// the arms could be told apart by their join keys alone. B8 writes a second
// kind of row — one per monitored loader binding, keyed on the binding's node —
// and the moment both exist, a cell sample standing at the same node as a
// binding, carrying the same payload, satisfies the threshold arm's join.
//
// IT WOULD BE THE WRONG NUMBER, not merely an extra one. A cell's projection
// divides ONE node's staged bin by that node's rate; a loader's divides the
// payload's whole in-loop total by the plant-wide rate. They answer different
// questions about different stock, and a score that mixed them would read as
// one figure about neither — which is exactly the failure the score exists to
// detect, arriving as data rather than as a bug.
//
// TEXT NOT NULL DEFAULT 'cell', AND THE DEFAULT IS THE BACKFILL. Every row
// written before this migration is a cell sample by construction: the only
// writer was pendingSamples, which is scoped to a running style's claims. So
// the default states a fact about the existing rows rather than guessing at
// one, and no UPDATE is needed to make it true.
//
// NO INDEX. The two arms already reach tte_samples through
// idx_tte_samples_place_time and its process sibling, and kind is a filter
// applied to rows those indexes have already narrowed to one place and payload
// — a handful per pass. An index on a column with two values, added to a table
// written once every two minutes, would be maintenance the write path pays for
// a scan it does not do.
//
// INERT TO AN OLDER BINARY. A pre-v122 Core never names the column in its
// INSERT and the default fills it, so a plant that rolls back keeps writing
// samples; they are all cell rows, which is what a pre-v122 binary only ever
// wrote anyway. ROLLBACK is DROP COLUMN, and it costs the ability to tell the
// two kinds apart, not any row.
func v122TTESampleKind(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`ALTER TABLE tte_samples ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'cell'`); err != nil {
		return fmt.Errorf("v122 tte_samples.kind: %w", err)
	}
	return nil
}

// v121StyleClaimLegs gives the plant-claims mirror the four node names that
// turn a claim from a point into an edge. It was written as 118 on a branch
// cut from a 117 head and renumbered to 121 when that branch met the
// sourceability work, which had already taken 118-120.
//
// WHAT THE MIRROR HOLDS TODAY is a set of nodes with payloads attached, which
// is enough to answer the only question it was built for — can this (process,
// style) be sourced. It is not enough to answer the demand loop's: a cell draws
// its inbound material FROM somewhere and returns its outbound TO somewhere,
// and a two-robot cell is paired with one or two other positions. Those four
// names exist on Edge's style_node_claims and stopped there, so a loop compiler
// on Core had nodes and no arcs between them.
//
// FOUR TEXT COLUMNS, NOT NULL WITH AN EMPTY-STRING DEFAULT, AND THE DEFAULT IS
// THE COMPATIBILITY STORY. Blank means the Edge did not report a leg, which is
// deliberately the same value an Edge too old to publish them leaves behind,
// because Core's answer to both is identical — it does not know this claim's
// legs — and a column that distinguished "unset" from "unreported" would be
// asking Core to act on a difference it can do nothing with. No backfill is possible and none
// is wanted: the mirror is replaced wholesale per process on every plant-claims
// message, so every process repopulates at its next publish (a spec edit, or
// the hourly snapshot at the latest), which is the same path that populates it
// after any other mirror gap.
//
// NOT NULLABLE, unlike the timestamp v117 added beside it. A nullable column is
// right when absence is a distinct FACT with its own meaning (a finding that
// has not happened). Here absence and blank are the same statement — no leg
// configured — and a NULL would only add a second spelling of it for every
// reader to handle.
//
// NO INDEX. Nothing queries by leg: the loop compiler reads whole processes,
// the same way the sourceability recompute does, and an index on a column no
// WHERE clause names is maintenance the write path pays for nothing. The next
// lane adds one if it turns out to need one.
//
// INERT TO AN OLDER BINARY. A pre-v121 Core never names these columns in an
// INSERT, and the defaults let its writes land unchanged — so a plant that
// rolls the binary back keeps ingesting plant.claims, it simply stops recording
// legs until it rolls forward again.
func v121StyleClaimLegs(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE style_claims
		ADD COLUMN IF NOT EXISTS inbound_source           TEXT NOT NULL DEFAULT '',
		ADD COLUMN IF NOT EXISTS outbound_destination     TEXT NOT NULL DEFAULT '',
		ADD COLUMN IF NOT EXISTS paired_core_node         TEXT NOT NULL DEFAULT '',
		ADD COLUMN IF NOT EXISTS second_paired_core_node  TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v121 style_claims leg columns: %w", err)
	}
	return nil
}

// v115OrderIntakeRefusals records the pair legs Core refused at intake.
//
// A refused request leaves no order row — the refusal is a reply and nothing
// else — so for one leg of a pair, the other leg's sibling pointer names a row
// that will never exist, and Core could not tell "refused" from "not received
// yet". Read as the second, the surviving leg waited for ever under swap-hold
// with only the anomaly board to notice. Complex intake writes a row here when
// it refuses a request that names a sibling, and the pair rule reads it when a
// partner's row is absent. See orders.IntakeRefusal.
//
// Keyed by the refused leg's edge uuid; a repeat refusal replaces the row. No
// retention: one row per refused pair leg, which is a defect-shaped event and
// not traffic. Inert to an older binary, which never reads it.
func v115OrderIntakeRefusals(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS order_intake_refusals (
		edge_uuid  TEXT PRIMARY KEY,
		station_id TEXT NOT NULL DEFAULT '',
		error_code TEXT NOT NULL,
		detail     TEXT NOT NULL DEFAULT '',
		refused_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		return fmt.Errorf("v115 order_intake_refusals: %w", err)
	}
	return nil
}

// v114DropOrdersSwapSparedAt removes the column migration 113 added, one batch
// after it, because the decision it recorded is gone.
//
// THE SPARE was "do not cancel a supply parked on a dry source just because its
// evac died". It existed to manage a HALF-DISPATCHED PAIR — the legs were two
// independently-dispatched orders, so one could be mid-wait while the other
// died. Under the pair rule both legs dispatch in one pass or neither does, so
// that state is unconstructible, and the death rule is unconditional: a leg
// going terminal takes its sibling with it. Nothing reads or writes the column.
//
// ── WHY THE DROP AND NOT JUST THE GO CODE ─────────────────────────────────
//
// 113 is left in place: it is history, it ran on the plants, and deleting an
// applied migration makes a fresh database disagree with a migrated one about
// which steps exist. Dropping here instead keeps both converging on the same
// shape — the DDL constant in store/schema no longer declares the column, so a
// fresh install never has it, and a migrated install loses it right here. A
// column removed from the CREATE TABLE and left on the live table is exactly the
// drift the schema-constant rule exists to prevent, arrived at from the deleting
// side.
//
// IF EXISTS, so this is a no-op on a database that never ran 113 and on one
// that has already run this.
//
// NOTHING IS LOST THAT MATTERED. The column was NULL for every leg that was
// never spared, which was almost all of them, and a spared leg's decision is
// already in order_history and in the audit row the spare wrote.
func v114DropOrdersSwapSparedAt(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders DROP COLUMN IF EXISTS swap_spared_at`); err != nil {
		return fmt.Errorf("v114 drop orders.swap_spared_at: %w", err)
	}
	return nil
}

// v113OrdersSwapSparedAt gives the swap peer-terminal spare somewhere durable to
// live.
//
// The spare — do NOT cancel a supply that is parked on a dry source just because
// its evac died, so the operator can stock the payload — was re-derived every
// scanner pass from queue_code == waiting_for_material. The same pass that
// spared the leg then held it (the swap-hold gate's dead-clearer arm, since
// deleted) and wrote
// waiting_for_partner over that code, so the next pass re-asked the question,
// got a different answer, and cancelled it. The spare survived exactly one pass
// and Springfield 2026-07-21's re-arm churn could recur.
//
// NULL is correct for every existing row and no backfill is possible or wanted:
// "was this leg spared" is a question about a decision that was never recorded,
// and inventing an answer for in-flight legs would spare legs nobody spared.
// Rows written before this column exists run out under the old rule.
func v113OrdersSwapSparedAt(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS swap_spared_at TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("v113 orders.swap_spared_at: %w", err)
	}
	return nil
}

// v112CMSMovementUnique makes a double-booked movement impossible to store.
//
// MORE THAN ONE EMITTER CAN REPORT THE SAME ARRIVAL. Hopkinsville 2026-09-08:
// order 2039 booked +2913 for CARRIER-0004 at SMN_04 twice — once at the
// intermediate dropoff (16:56:59) and again when the order completed
// (17:05:29). Both are real events in the engine; neither is a replay; and the
// CMS subscription cannot tell from a BinUpdatedEvent that it has already
// recorded that arrival.
//
// The application cannot close this on its own. A check-then-insert races
// between two emitters on different goroutines, and the second insert is the
// one that books a transfer that never happened. A unique index is the only
// thing that actually holds, which is why this is a constraint rather than a
// guard in RecordMovementTransactions.
//
// THE KEY DELIBERATELY INCLUDES delta AND cat_id. Two legitimate movements of
// the same bin to the same node under one order would have to carry the same
// part and the same quantity to collide, which is a repeat rather than a second
// movement. order_id IS NULL is excluded entirely: a clear carries no order, and
// two clears of the same bin at the same node ARE two separate departures.
//
// NULLS NOT DISTINCT because the default would let a movement with no bin_id
// duplicate freely — Postgres treats NULLs as distinct in a unique index, so
// the one shape with nothing to compare on would be the one shape unguarded.
// Requires Postgres 15+; both plants run 15.18.
//
// NULLS NOT DISTINCT because the default would let a movement with no bin_id
// duplicate freely -- Postgres treats NULLs as distinct in a unique index, so
// the one shape with nothing to compare on would be the one shape unguarded.
// Requires Postgres 15+; both plants run 15.18.
//
// Pre-existing duplicates are collapsed first, keeping the LOWEST id — the row
// booked when the movement physically happened, rather than the one a later
// completion re-reported.
func v112CMSMovementUnique(tx *sql.Tx) error {
	if _, err := tx.Exec(`
		DELETE FROM cms_transactions a
		USING cms_transactions b
		WHERE a.order_id IS NOT NULL
		  AND a.order_id = b.order_id
		  AND a.bin_id   IS NOT DISTINCT FROM b.bin_id
		  AND a.node_id  = b.node_id
		  AND a.cat_id   = b.cat_id
		  AND a.delta    = b.delta
		  AND a.id > b.id`); err != nil {
		return fmt.Errorf("v112 collapse duplicate movements: %w", err)
	}
	if _, err := tx.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_cms_txn_one_movement
		ON cms_transactions (order_id, bin_id, node_id, cat_id, delta)
		NULLS NOT DISTINCT
		WHERE order_id IS NOT NULL`); err != nil {
		return fmt.Errorf("v112 unique movement index: %w", err)
	}
	return nil
}

// v111CMSLocationNode records WHERE THE MATERIAL ACTUALLY WAS, beside the
// boundary that location resolves to.
//
// The two are different questions and the table only ever answered one of them.
// node_id/node_name hold the TAGGED ANCESTOR — the node carrying cms_storeroom,
// which is what StockLocation derives from. rowsAtBoundary stamped that and
// nothing else, so every Hopkinsville row reads `Supermarket Area`, a GROUP in
// the tree rather than a place a carrier can stand. The concrete node was
// already in hand at emission (BuildClearTransactions receives it as
// ev.NodeID and uses it only to FIND the boundary) and was then dropped.
//
// IT IS A SECOND COLUMN, NOT A REPLACEMENT. StockLocation still comes from the
// boundary, so a row needs both: the place, and the storeroom that place
// belongs to. Collapsing them would trade one missing answer for the other.
//
// Additive and nullable-by-default: rows written before this migration have no
// concrete node and never will, because the value was not recorded at the time
// and cannot be inferred afterwards — the boundary is an ancestor of many nodes
// and the walk is not reversible. They are left empty rather than backfilled
// with a guess.
func v111CMSLocationNode(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE cms_transactions
		ADD COLUMN IF NOT EXISTS location_node_id BIGINT,
		ADD COLUMN IF NOT EXISTS location_node_name TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v111 cms_transactions.location_node: %w", err)
	}
	return nil
}

// v110EdgeRegistryTimezone adds the plant display zone each edge reports on
// register and heartbeat, so the /edges page shows every station's clock zone
// in one table. The observability half of plant-local display (brief §4 Item
// C): wrongness becomes visible from one page instead of by SSH.
//
// Written from the wire (EdgeRegister/EdgeHeartbeat .Timezone) and never by a
// human — it records what the edge process is ON, so a zone saved on the edge
// but not yet restarted stays blank here until the restart actually happens.
// An unconfigured edge sends "" and the table shows the emptiness, which is
// the "go set it" signal. Additive only: pre-v110 rows are NULL, rendered as
// unknown rather than guessed.
//
// NUMBERED 110, NOT 99, AND THAT RENUMBER IS THE MERGE. It was authored as v99
// on a branch cut from main when 98 was the head; this branch had meanwhile
// taken 99 through 109. Two branches cannot both own a version — the number is
// the identity the migrator records, not a label — so the later-merged one
// moves to the tip. The body is unchanged and the column is the same column.
//
// The one database this can bite is a dev box that already ran the migration
// AS v99: it has the column and a schema_migrations row 99, so v110's
// ColumnExists predicate correctly skips the re-add, but row 99 now blocks
// THIS branch's v99 (the parts_per_cycle rename) from ever running there. That
// box needs `down -v`, same as the renumbered chain already required. No plant
// is affected — Springfield is on 67 and Hopkinsville on 53.
func v110EdgeRegistryTimezone(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE edge_registry
		ADD COLUMN IF NOT EXISTS timezone TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v110 edge_registry.timezone: %w", err)
	}
	return nil
}

// v109ManifestLineConstraints closes the two shapes the entry doors used to
// allow, AFTER the correction that makes them satisfiable.
//
// ORDER IS THE WHOLE SAFETY ARGUMENT, and it is why these are not part of v107.
// A constraint added before v108 would be asserting a property of values that
// were about to be replaced; added after, it is asserting a property of the
// corrected ones. Both are satisfied at Springfield and Hopkinsville today
// (measured: 144 lines, every one non-blank, no payload carrying the same value
// twice), so this migration adds two constraints and changes no row — and if a
// plant has since acquired a row that violates one, the ALTER refuses by name
// rather than the constraint quietly not existing.
//
// THE UNIQUE INDEX IS ON (payload_id, part_number), which is what a manifest
// means: a payload's line for a part is THE line for that part, and its
// per-cycle ratio is that part's ratio. Two lines for one part are two answers
// to one question, and the count a bin ships is uop_remaining x whichever the
// reader saw first.
//
// THE CHECK REFUSES A BLANK. A blank line names nothing, counts nothing, and
// resolves to no part; the doors already refuse one and this is the floor under
// them. It is written as NOT VALID + VALIDATE so the table is not held under an
// exclusive lock while every row is scanned — the same reason the loader
// migrations do it, on a table small enough that it hardly matters and a
// pattern worth being consistent about.
func v109ManifestLineConstraints(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_payload_manifest_payload_part
		ON payload_manifest (payload_id, part_number)`); err != nil {
		return fmt.Errorf("v109 unique (payload_id, part_number): %w", err)
	}
	if _, err := tx.Exec(`DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint con
				JOIN pg_class rel ON rel.oid = con.conrelid
				WHERE rel.relname = 'payload_manifest'
				  AND con.conname = 'payload_manifest_part_number_not_blank'
			) THEN
				ALTER TABLE payload_manifest
					ADD CONSTRAINT payload_manifest_part_number_not_blank
					CHECK (part_number <> '') NOT VALID;
			END IF;
		END $$`); err != nil {
		return fmt.Errorf("v109 add blank-part check: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE payload_manifest
		VALIDATE CONSTRAINT payload_manifest_part_number_not_blank`); err != nil {
		return fmt.Errorf("v109 validate blank-part check — a manifest line names no part, "+
			"which the entry doors refuse and this constraint is the floor under: %w", err)
	}
	return nil
}

// v107Parts gives a part its own row, with BOTH of its names on it.
//
// A part is known by two identifiers belonging to two different systems: the
// PART NUMBER CMS books against, and the CAT ID a cell's PLC declares it is
// running. They name the same physical thing, and they lived in different
// tables under names that described each other's contents — which is how a cat
// id came to be typed into all 144 payload_manifest.part_number rows.
//
// CAT ID FOLLOWS THE PART, NOT THE CELL (owner ruling, 2026-09-06). A consume
// cell combining four parts mints a new cat id for the part it outputs; the
// four inputs each carry their own, made at their own sub-cells. So the cat id
// is a property of the part and sits beside its part number on one row.
//
// THE FK IS THE STRUCTURAL GUARD, and it is why this is a table rather than a
// convention: a cat id cannot be WRITTEN into a manifest line if the line
// points at a parts row. Validation can be forgotten at a door — there were six
// doors into this column and one had none at all — and a foreign key cannot.
//
// part_id IS NULLABLE and the NOT NULL does not land here. v108 re-points every
// line it can seed without inventing anything; the kit components are typed in
// by hand afterwards, and a constraint refusing them in the meantime would
// refuse a plant its own boot.
func v107Parts(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS parts (
		id          BIGSERIAL PRIMARY KEY,
		part_number TEXT NOT NULL UNIQUE,
		catid       TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		return fmt.Errorf("v107 create parts: %w", err)
	}
	// NOT unique: two parts sharing a cat id is a data error worth SEEING, and
	// a unique index would turn it into a migration that will not run.
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_parts_catid ON parts(catid) WHERE catid <> ''`); err != nil {
		return fmt.Errorf("v107 index parts.catid: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE payload_manifest
		ADD COLUMN IF NOT EXISTS part_id BIGINT REFERENCES parts(id)`); err != nil {
		return fmt.Errorf("v107 add payload_manifest.part_id: %w", err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_payload_manifest_part ON payload_manifest(part_id)`); err != nil {
		return fmt.Errorf("v107 index payload_manifest.part_id: %w", err)
	}
	return nil
}

// PlantConfirmStrayManifestLinesEnv names the environment variable that
// authorises v108 to DELETE manifest lines. Without it, v108 deletes none.
//
// Set it to "1" only after somebody has stood at the plant and confirmed the
// payload it names is not a real kit. The two candidates at Springfield
// (payloads 15 and 27) each carry two lines whose values are two OTHER
// payloads' lines, inserted minutes after them in the same session — the shape
// of a copy-through, and the owner reads it as one. It is still a deletion of
// production rows, so it waits for a person.
const PlantConfirmStrayManifestLinesEnv = "SHINGO_CONFIRM_STRAY_MANIFEST_LINES"

// v108SeedPayloadCode and v108SeedPartNumber name Hopkinsville's seeded test
// row, which v108 deletes.
//
// SPELLED ONCE BECAUSE TWO PLACES HAVE TO AGREE: the DELETE that removes the row
// and the exemption that tells the verify predicate the removal was deliberate.
// When they disagreed, v108 refused its own act — HK 2026-09-07, where the
// correction deleted this row, saw Test-Payload's derived cat-id set go empty,
// refused the whole transaction, and took Core down on every boot because a
// failed migration fails `open database`. The migration was unrunnable at the one
// plant that carries the row.
const (
	v108SeedPayloadCode = "Test-Payload"
	v108SeedPartNumber  = "0123"
)

// v108CorrectManifestIdentity is the data half: mint a part per payload, move
// the old manifest value onto that part as its cat id, re-point the line.
//
// WHAT THE OLD VALUES ARE. Every one of the 144 lines at the two plants holds a
// cat id, and they were never wrong — only mislabeled. The form's identity
// input renders placeholder="CATID" and the importer documents its column as
// "Manifest Part (CATID)", so this MOVES the values rather than replacing them.
// Nothing is invented and no map from IT is needed.
//
// WHERE THE PART NUMBER COMES FROM (owner ruling A3, 2026-09-06): CMS books
// against the payload code, and for a payload holding ONE part the payload code
// IS that part's number. So a single-line payload seeds
// (part_number := payloads.code, catid := the old line value) and its line
// re-points — ~140 of the 144 lines, in two statements.
//
// KIT LINES ARE NOT SEEDED, deliberately. A kit's payload code names the KIT,
// so it is nobody's component part number and there is nothing in the database
// that is. Those lines keep their value and a NULL part_id until a person types
// the component's number on the payloads page. Every cat-id read goes through
// both states for exactly that window.
//
// THE PREDICATE IS THE POINT. The wrong-part-on-press guard derives its
// expected set from these values; an empty set is INERT rather than loud; and
// the live monitors at both plants carry no manual pin at all. A correction
// that quietly emptied a set would disarm those cells with nothing in any log.
// So this computes every payload's derived cat-id set before and after and
// refuses the whole transaction on any difference it did not make on purpose.
func v108CorrectManifestIdentity(tx *sql.Tx) error {
	before, err := derivedCATIDsByPayload(tx)
	if err != nil {
		return fmt.Errorf("v108 snapshot derived cat ids: %w", err)
	}

	// THE PAYLOADS THIS MIGRATION CHANGES THE CAT-ID SET OF ON PURPOSE, and why.
	// The verify predicate at the bottom skips exactly these and nothing else.
	// It has to: a refusal on the migration's own deliberate act makes the
	// correction unrunnable, and an unrunnable migration is a plant that will not
	// boot.
	intended := map[string]string{}

	// Hopkinsville's seeded test row, named exactly — this deletes that row and
	// nothing that merely looks like it.
	res, err := tx.Exec(`DELETE FROM payload_manifest pm
		USING payloads p
		WHERE p.id = pm.payload_id AND p.code = $1 AND pm.part_number = $2`,
		v108SeedPayloadCode, v108SeedPartNumber)
	if err != nil {
		return fmt.Errorf("v108 delete the %s seed row: %w", v108SeedPayloadCode, err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		// REGISTERED, NOT JUST LOGGED. This leaves the payload with no manifest
		// line at all, so its derived set goes empty — which is precisely the
		// change the predicate below exists to refuse. Without this line the
		// migration refuses itself.
		intended[v108SeedPayloadCode] = fmt.Sprintf("the %d seeded test row(s) named %s were deleted",
			n, v108SeedPartNumber)
		log.Printf("migrations: v108 deleted %d %s/%s seed row(s)",
			n, v108SeedPayloadCode, v108SeedPartNumber)
	}

	// The stray lines, and only with a person's say-so. STRUCTURAL rather than
	// by id: a line on a MULTI-line payload whose value is also carried by a
	// DIFFERENT payload's line. That is the copy-through shape the census
	// measured, and it cannot match a real kit component unless that component
	// is also somebody else's entire payload.
	strays, err := scanCodeValuePairs(tx.Query(`SELECT p.code, pm.part_number
		FROM payload_manifest pm
		JOIN payloads p ON p.id = pm.payload_id
		WHERE (SELECT count(*) FROM payload_manifest x WHERE x.payload_id = pm.payload_id) > 1
		  AND EXISTS (SELECT 1 FROM payload_manifest y
		              WHERE y.part_number = pm.part_number AND y.payload_id <> pm.payload_id)
		ORDER BY p.code, pm.part_number`))
	if err != nil {
		return fmt.Errorf("v108 find stray manifest lines: %w", err)
	}
	confirmed := os.Getenv(PlantConfirmStrayManifestLinesEnv) == "1"
	for _, st := range strays {
		if !confirmed {
			log.Printf("migrations: v108 payload %s carries a line (%s) that another payload also carries "+
				"— left in place. If it is copy-through rather than a kit component, set %s=1 and re-run",
				st.code, st.value, PlantConfirmStrayManifestLinesEnv)
			continue
		}
		intended[st.code] = fmt.Sprintf("the stray line %s was deleted with %s=1",
			st.value, PlantConfirmStrayManifestLinesEnv)
		log.Printf("migrations: v108 deleting stray manifest line %s from payload %s (%s=1)",
			st.value, st.code, PlantConfirmStrayManifestLinesEnv)
	}
	if confirmed && len(strays) > 0 {
		if _, err := tx.Exec(strayManifestLineDeleteSQL); err != nil {
			return fmt.Errorf("v108 delete stray manifest lines: %w", err)
		}
	}

	// Mint a part for every payload now holding exactly one line and move that
	// line's value onto it. ON CONFLICT so a re-run, or a part somebody already
	// typed in by hand, is not a failure — and the cat id only fills in when the
	// part has none, because a typed value is the more recent human statement.
	if _, err := tx.Exec(`INSERT INTO parts (part_number, catid)
		SELECT p.code, pm.part_number
		  FROM payloads p
		  JOIN payload_manifest pm ON pm.payload_id = p.id
		 WHERE (SELECT count(*) FROM payload_manifest x WHERE x.payload_id = p.id) = 1
		ON CONFLICT (part_number) DO UPDATE
		   SET catid = CASE WHEN parts.catid = '' THEN excluded.catid ELSE parts.catid END,
		       updated_at = NOW()`); err != nil {
		return fmt.Errorf("v108 mint parts from single-line payloads: %w", err)
	}
	repointed, err := tx.Exec(`UPDATE payload_manifest pm
		SET part_number = p.code, part_id = pt.id
		FROM payloads p, parts pt
		WHERE pm.payload_id = p.id
		  AND pt.part_number = p.code
		  AND (SELECT count(*) FROM payload_manifest x WHERE x.payload_id = p.id) = 1`)
	if err != nil {
		return fmt.Errorf("v108 re-point single-line manifest lines: %w", err)
	}
	n, _ := repointed.RowsAffected()
	log.Printf("migrations: v108 re-pointed %d single-line manifest row(s) onto their parts", n)

	after, err := derivedCATIDsByPayload(tx)
	if err != nil {
		return fmt.Errorf("v108 re-read derived cat ids: %w", err)
	}
	var diffs []string
	for code, was := range before {
		if _, onPurpose := intended[code]; onPurpose {
			continue // this migration changed it on purpose; named below, not refused
		}
		if now := after[code]; now != was {
			diffs = append(diffs, fmt.Sprintf("  payload %s: was %q, now %q", code, was, now))
		}
	}
	for code, now := range after {
		_, seen := before[code]
		_, onPurpose := intended[code]
		if !seen && !onPurpose {
			diffs = append(diffs, fmt.Sprintf("  payload %s: was (none), now %q", code, now))
		}
	}
	if len(diffs) > 0 {
		sort.Strings(diffs)
		return fmt.Errorf("v108 REFUSED: %d payload(s) would leave this correction with a different "+
			"cat-id set than they entered it with, and a changed set silently arms or disarms the "+
			"wrong-part guard at whatever cell runs them:\n%s",
			len(diffs), strings.Join(diffs, "\n"))
	}

	// EXEMPTED IS NOT UNNOTICED. Skipping these is what makes the migration
	// runnable at all; saying nothing about them would hand back exactly the
	// silence this predicate exists to break. An EMPTY set after the change means
	// no wrong-part guard for whatever cell runs that payload, so it is spelled
	// out rather than left for someone to infer from an absence.
	exempted := make([]string, 0, len(intended))
	for code, why := range intended {
		note := ""
		if after[code] == "" {
			note = " — its set is now EMPTY, so any cell running this payload has NO " +
				"wrong-part guard until a person enters one"
		}
		exempted = append(exempted, fmt.Sprintf("  payload %s: %q -> %q (%s)%s",
			code, before[code], after[code], why, note))
	}
	if len(exempted) > 0 {
		sort.Strings(exempted)
		log.Printf("migrations: v108 changed %d payload(s) derived cat-id set ON PURPOSE and did "+
			"not refuse them:\n%s", len(exempted), strings.Join(exempted, "\n"))
	}
	return nil
}

// RunManifestIdentityCorrection runs v108's body against an already-migrated
// database, in its own transaction.
//
// IT EXISTS FOR THE TESTS, AND FOR ONE OPERATIONAL CASE. The template database
// every docker test opens has already migrated, so a test that wants to watch
// the correction run has to be able to ask for it. The operational case is the
// same shape: after a person has entered a kit's components by hand, or set
// SHINGO_CONFIRM_STRAY_MANIFEST_LINES, the correction has more it can finish —
// and re-running it is safe by construction, because every statement in it is
// an upsert or a no-op against rows already in their corrected shape.
func RunManifestIdentityCorrection(db *DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := v108CorrectManifestIdentity(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// strayManifestLineDeleteSQL deletes exactly the rows v108's stray query names.
// The predicate is spelled twice and must stay identical: a report and a
// deletion that describe different rows is the worst possible version of this.
const strayManifestLineDeleteSQL = `DELETE FROM payload_manifest pm
	WHERE (SELECT count(*) FROM payload_manifest x WHERE x.payload_id = pm.payload_id) > 1
	  AND EXISTS (SELECT 1 FROM payload_manifest y
	              WHERE y.part_number = pm.part_number AND y.payload_id <> pm.payload_id)`

type codeValuePair struct{ code, value string }

func scanCodeValuePairs(rows *sql.Rows, qErr error) ([]codeValuePair, error) {
	if qErr != nil {
		return nil, qErr
	}
	defer rows.Close()
	var out []codeValuePair
	for rows.Next() {
		var p codeValuePair
		if err := rows.Scan(&p.code, &p.value); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// derivedCATIDsByPayload reads what the Edge's guard would derive: per payload
// code, the DISTINCT cat ids its manifest lines resolve to, comma-joined in
// order. It reads through BOTH states of a line — the part's catid once the
// line is re-pointed, the line's own value while it is not — which is the
// expression payloads.PayloadCATIDs shipped when v108 ran. It is frozen with the
// migration: PayloadCATIDs has since stopped reading a linked part's blank cat
// id as its part number (2026-10-14), and this check measures v108's own
// re-point, not the catalog of today.
func derivedCATIDsByPayload(tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.Query(`SELECT p.code,
			string_agg(DISTINCT COALESCE(NULLIF(pt.catid, ''), pm.part_number), ','
				ORDER BY COALESCE(NULLIF(pt.catid, ''), pm.part_number))
		FROM payload_manifest pm
		JOIN payloads p ON p.id = pm.payload_id
		LEFT JOIN parts pt ON pt.id = pm.part_id
		WHERE COALESCE(NULLIF(pt.catid, ''), pm.part_number) <> ''
		GROUP BY p.code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var code, joined string
		if err := rows.Scan(&code, &joined); err != nil {
			return nil, err
		}
		out[code] = joined
	}
	return out, rows.Err()
}

// v106DropDemands removes the demands table.
//
// ZERO ROWS AT BOTH PLANTS, FOR ITS WHOLE LIFE. It modelled a per-part
// production quota — a target qty, a produced counter, and the remainder — and
// no operator ever entered one. The page that created them is deleted with it.
//
// ITS ONE WRITER WROTE INTO NOTHING. HandleBinUOPDelta called IncrementProduced
// on every production tick, an UPDATE keyed by cat_id that matched no row and
// no-oped every time. No query read produced_qty back: not a page, not a
// report, not the replenishment math. The production history the counter looked
// like it was keeping is in bin_uop_ledger and its daily roll-up, written by
// the same delta a few lines earlier.
//
// AND ITS KEY COLUMN WAS THE CROSSED WIRE IN MINIATURE: `cat_id`, validated
// against the payload CATALOG — so the value a human typed under a cat-id label
// had to be a payload code to be accepted at all. The name and the check
// disagreed in the same direction as payload_manifest.part_number. Nothing has
// to be decided about which one it should have been.
//
// NOT demand_registry, AND NOT demand_origins. Those are different tables with
// the same word in their names: the registry is the derived payload→loader map
// the threshold monitor runs on, and the episodes are the live demand grain
// behind /demand-episodes. Both are untouched. Only the quota table goes.
//
// The baseline CREATE goes with it — a dropped table the baseline still creates
// comes back on the next fresh install, which is the failure v92 named for
// production_log and v104 re-proved for corrections.
func v106DropDemands(tx *sql.Tx) error {
	_, err := tx.Exec(`DROP TABLE IF EXISTS demands`)
	return err
}

// LinesideBucketsUniqueConstraintV105 is the post-v105 name of the uniqueness
// constraint. The pre-v105 name (LinesideBucketsUniqueConstraint, still what
// the baseline creates) says "part" about a column that holds a payload code;
// v105 renames the constraint with the column so the two agree.
//
// A rename, not a drop-and-add: the constraint's index is the bucket key and
// dropping it — even inside a transaction — is a needless rebuild on a table
// the applier writes on every consume tick.
const LinesideBucketsUniqueConstraintV105 = "lineside_buckets_node_pair_style_payload_key"

// v105LinesideBucketPayloadCode collapses lineside_buckets' two payload columns
// into one, named payload_code, and it is a correctness fix wearing a rename.
//
// THE TABLE HELD THE SAME KIND OF VALUE TWICE:
//
//   - The KEY (created as part_number, briefly cat_id at v105) — what the
//     UPSERT conflicts on, what the GC matches, what the Edge accumulates
//     under. Every writer feeds it a payload code: the release modal's chips
//     are the claim's ALLOWED PAYLOAD CODES, the consume tick drains by
//     payload, and Edge's own ListLinesideLevels joins it straight against
//     process_node_runtime_states.lineside_payload_code.
//   - A separate payload_code LATCH (v20), added so SystemUOPForPayload could
//     sum bins and buckets per payload. It was written from whichever BIN the
//     reporting Edge had at the node.
//
// ON A SINGLE-PAYLOAD NODE THOSE AGREE. On a node that allows several — where
// an operator pulls payload B off a bin holding payload A — they do not, and
// the SUM used the latch: B's stock counted toward A's on-hand, inflating it
// and suppressing A's replenishment. That is the Springfield 74576 shape
// reached by a third route, and the fix is to stop storing the answer twice.
//
// THE KEY'S VALUE WINS, because the key is the pile's own identity and the
// latch is a fact about a bin that happened to be nearby. Rows where the two
// disagree change attribution, which is the point; the count is logged so the
// change is visible rather than silent.
func v105LinesideBucketPayloadCode(tx *sql.Tx) error {
	// The key column is part_number on a database that never ran v105 and
	// cat_id on one that did. Idempotent by inspection: PostgreSQL has no
	// RENAME COLUMN IF EXISTS.
	keyCol := ""
	for _, c := range []string{"part_number", "cat_id"} {
		if schema.ColumnExists(tx, "lineside_buckets", c) {
			keyCol = c
			break
		}
	}
	if keyCol == "" {
		return nil // already collapsed
	}

	// Report what changes attribution before it changes. A disagreement is
	// expected on exactly the multi-payload nodes described above; zero is the
	// answer at a plant that only ever ran single-payload consume cells.
	var reattributed int
	if err := tx.QueryRow(fmt.Sprintf(`SELECT count(*) FROM lineside_buckets
		WHERE COALESCE(payload_code, '') <> '' AND payload_code <> %s`, keyCol)).Scan(&reattributed); err != nil {
		return fmt.Errorf("v105 count re-attributed buckets: %w", err)
	}
	if reattributed > 0 {
		log.Printf("migrations: v105 %d lineside_bucket row(s) had a latched payload_code "+
			"different from their key; the key wins and their stock now counts toward the "+
			"payload they are a pile of, not the payload of the bin that was at the node",
			reattributed)
	}

	// Drop the latch and its index, then rename the key onto the freed name.
	// Renaming the key preserves the unique constraint and its index, which is
	// the bucket's identity — a drop-and-recreate would rebuild it for nothing.
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_lineside_buckets_payload`); err != nil {
		return fmt.Errorf("v105 drop idx_lineside_buckets_payload: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE lineside_buckets DROP COLUMN IF EXISTS payload_code`); err != nil {
		return fmt.Errorf("v105 drop lineside_buckets.payload_code latch: %w", err)
	}
	if _, err := tx.Exec(fmt.Sprintf(
		`ALTER TABLE lineside_buckets RENAME COLUMN %s TO payload_code`, keyCol)); err != nil {
		return fmt.Errorf("v105 rename lineside_buckets.%s: %w", keyCol, err)
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_lineside_buckets_payload ON lineside_buckets(payload_code)`); err != nil {
		return fmt.Errorf("v105 recreate idx_lineside_buckets_payload: %w", err)
	}

	// The constraint name travels with the column it describes. Guarded by
	// introspection because the old name is only present on a database that
	// reached here through the baseline or v65.
	if _, err := tx.Exec(fmt.Sprintf(`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM pg_constraint con
				JOIN pg_class rel ON rel.oid = con.conrelid
				WHERE rel.relname = 'lineside_buckets' AND con.conname = '%s'
			) THEN
				ALTER TABLE lineside_buckets RENAME CONSTRAINT %s TO %s;
			END IF;
		END $$`, LinesideBucketsUniqueConstraint,
		LinesideBucketsUniqueConstraint, LinesideBucketsUniqueConstraintV105)); err != nil {
		return fmt.Errorf("v105 rename lineside_buckets unique constraint: %w", err)
	}
	return nil
}

// v104DropCorrections removes the corrections table.
//
// NOTHING WRITES IT AND NOTHING READS IT. There is no INSERT, no SELECT and no
// store method anywhere in the tree; the one query that sounds like it counts
// corrections reads bin_uop_ledger (store/bins/ledger_integrity.go), which is
// where a count adjustment has actually been recorded for as long as that
// ledger has existed. What the table describes — a per-node, per-bin correction
// with a reason and an actor — is the ledger's job, and the ledger does it.
//
// EMPTY AT BOTH PLANTS, CHECKED BEFORE THE DROP: zero rows in corrections, and
// zero cms_transactions with source_type='correction'. The second half matters
// because a correction reaching CMS by that source type would have been the one
// way this table's concept was still live downstream, and it is not.
//
// A table with a plausible name and no writer is worse than no table: it reads
// as the place corrections go, so the next person to need one puts it there,
// and their rows are then invisible to every count that reads the ledger.
func v104DropCorrections(tx *sql.Tx) error {
	_, err := tx.Exec(`DROP TABLE IF EXISTS corrections`)
	return err
}

// v103DropCMSPostingBatchKey removes two things v102 added that nothing reads.
//
// batch_key was a uuid generated per POST, written twice, scanned on every read
// and consulted by nothing: not in the wire body, not in a query, not on a
// page. `id` already identifies a posting, and body_sha already identifies what
// was sent — a second identifier that no code and no operator ever asks for is
// a column every future reader has to work out the purpose of.
//
// idx_cms_postings_txid indexed transaction_id WHERE transaction_id <> ”, and
// the only predicate anywhere touching that column is the health query's
// `transaction_id = ”` — which the index's own WHERE clause EXCLUDES. It could
// not serve the one query that might have wanted it.
//
// A migration rather than an edit to v102, even though v102 has never run at a
// plant: batch_key is NOT NULL with no default, so any dev database that has
// already applied v102 would refuse every insert the moment the writer stopped
// supplying it. DROP COLUMN is correct on a fresh database and on that one.
func v103DropCMSPostingBatchKey(tx *sql.Tx) error {
	for _, s := range []string{
		`ALTER TABLE cms_postings DROP COLUMN IF EXISTS batch_key`,
		`DROP INDEX IF EXISTS idx_cms_postings_txid`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v103 drop cms_postings batch_key: %w", err)
		}
	}
	return nil
}

// v98LoaderChangeoverLoadDirective moves the changeover load directive onto the
// loader, which is the thing it describes.
//
// It lived on style_node_claims, keyed (style, node) — so a loader serving six
// styles carried six copies of one policy and they had to be kept in step by
// hand. Whether a station's card is commandeered during a changeover is a fact
// about that station and how it is run, not about which style happens to be
// active. bin_loaders is UNIQUE (core_node_name, role), which is the cardinality
// the flag always wanted, and it is where the rest of a loader's setup already
// lives — including set-window-bin-types, the neighbouring decision.
//
// Default false: a loader that has not been told to take a directive behaves
// exactly as it does today.
func v98LoaderChangeoverLoadDirective(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loaders
		ADD COLUMN IF NOT EXISTS changeover_load_directive BOOLEAN NOT NULL DEFAULT FALSE`); err != nil {
		return fmt.Errorf("v98 bin_loaders.changeover_load_directive: %w", err)
	}
	return nil
}

// v133StyleClaimsContainmentDestination adds the plant-claims mirror's quality
// containment route: where a contained payload's bins divert instead of the
// claim's ordinary FG outbound destination. Blank = unconfigured = the divert
// is inert, so every existing mirrored claim reads exactly as it did before
// the column existed. The mirror is owned by the plant.claims feed (the
// handler DELETEs and re-INSERTs a process's rows per message), so there is
// no backfill and nothing to preserve.
func v133StyleClaimsContainmentDestination(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE style_claims
		ADD COLUMN IF NOT EXISTS containment_destination TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v133 style_claims.containment_destination: %w", err)
	}
	return nil
}

// v159StyleClaimsPartialDestination adds the plant-claims mirror's partial
// route: where a claim's carrier goes when it leaves the line unfinished. Blank
// = where a full goes, so every existing mirrored claim reads exactly as it did
// before the column existed. The mirror is owned by the plant.claims feed, so
// there is no backfill and nothing to preserve.
func v159StyleClaimsPartialDestination(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE style_claims
		ADD COLUMN IF NOT EXISTS partial_destination TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v159 style_claims.partial_destination: %w", err)
	}
	return nil
}

// v160BinsHeldSince adds the time an unfinished carrier entered a partial home of
// its own part. It is written at those two moments only (an arrival in the home,
// a count declared there) and cleared by any other arrival; loaded_at stays the
// carrier's original load and is not the call-back order. NULL on every
// existing bin: nothing is held until the feature runs.
func v160BinsHeldSince(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bins ADD COLUMN IF NOT EXISTS held_since TIMESTAMPTZ`); err != nil {
		return fmt.Errorf("v160 bins.held_since: %w", err)
	}
	return nil
}

// v134QualityContainment creates the quality-containment state.
//
// payload_containment is the per-PAYLOAD flag (one row per payload code):
// a quality alert on a part turns `active` on, and every FG-bound delivery of
// that payload diverts to its claim's containment destination instead. The
// audit columns name who activated/deactivated and when — a containment that
// nobody can attribute is a containment nobody can defend, so they are NOT
// optional columns someone fills later; the store writes them on every set.
//
// bins.quality_hold is the per-BIN marker an operator's "Send to Quality
// Hold" sets: it holds THAT bin (its containment move is created by the
// station action) and keeps it from being re-sourced or re-released to FG
// while it waits. hold_by/hold_at are the same audit discipline as the flag.
//
// All three default to "nothing contained" — an existing plant reads as it
// always did the moment this migration lands.
func v134QualityContainment(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS payload_containment (
			payload_code    TEXT PRIMARY KEY,
			active          BOOLEAN NOT NULL DEFAULT FALSE,
			reason          TEXT NOT NULL DEFAULT '',
			activated_by    TEXT NOT NULL DEFAULT '',
			activated_at    TIMESTAMPTZ,
			deactivated_by  TEXT NOT NULL DEFAULT '',
			deactivated_at  TIMESTAMPTZ,
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE bins ADD COLUMN IF NOT EXISTS quality_hold BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE bins ADD COLUMN IF NOT EXISTS hold_by TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE bins ADD COLUMN IF NOT EXISTS hold_at TIMESTAMPTZ`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v134 quality containment: %w", err)
		}
	}
	return nil
}

// v97OrderKeyRoute adds the two SEER robot-selection hints an order carries
// from its Edge claim to the moment it is handed to the fleet.
//
// PERSISTED RATHER THAN PASSED because intake and dispatch are separated by
// time: a complex order can sit queued for a starving sibling, a lane, or a
// slot, and the request that named its route is long gone by the time
// stepsToBlocks runs. Every other create-time fact the fleet request needs
// (priority, payload, steps) is a column for the same reason.
//
// key_route is a JSON array because ORDER IS MEANINGFUL to SEER; ” and 'null'
// both read back as no route.
func v97OrderKeyRoute(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS key_route TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v97 orders.key_route: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS key_task TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v97 orders.key_task: %w", err)
	}
	return nil
}

// v96BinAnomalyNote adds the free-text note that travels with a transit anomaly.
//
// A bin stranded at _TRANSIT is found by an operator walking the plant, and most
// of that job is the FINDING. anomaly_at said only that a bin was lost; this
// column says where the robot carrying it last was — coordinates, station, and
// what its deck reported — so the search starts at a map pin.
//
// Free text rather than typed columns, deliberately. This is evidence for a
// human, not a dimension anything queries: nothing groups by a robot's X, and a
// schema that pretended otherwise would need six columns and a migration every
// time the inference learned to say something new.
//
// ROLLBACK: a pre-v96 binary never reads or writes it; the column sits unused.
func v96BinAnomalyNote(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bins ADD COLUMN IF NOT EXISTS anomaly_note TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("v96 bins.anomaly_note: %w", err)
	}
	return nil
}

// MigrationsFailingTheirPostCondition returns every RECORDED-APPLIED migration
// whose verify is false right now — the set the self-heal would re-run on the
// next boot.
//
// On a freshly migrated database this must be EMPTY. A non-empty answer means
// those migrations re-run on every single boot, each printing "recorded as
// applied but post-condition fails" — which is the self-heal's only alarm, and
// an alarm that fires on every healthy boot is one nobody reads.
//
// The shape that produces it: a CREATE whose verify asserts its table exists,
// retired later by a DROP whose verify asserts it does not. Both recorded, both
// failing, forever. The end state stays correct — they are idempotent and the
// drop runs last — which is exactly why it can survive unnoticed.
func (db *DB) MigrationsFailingTheirPostCondition() []string {
	var out []string
	for _, m := range migrationList() {
		if m.verify == nil {
			continue
		}
		var applied bool
		if err := db.QueryRow(
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, m.version,
		).Scan(&applied); err != nil || !applied {
			continue
		}
		if !m.verify(db.DB) {
			out = append(out, fmt.Sprintf("v%d (%s)", m.version, m.name))
		}
	}
	return out
}

// v77RobotConfidence creates the localization-confidence collection tables.
//
// SEER publishes rbk_report.confidence (0.0–1.0) on every /robotsStatus poll
// and Core has been discarding it at unmarshal. Nothing retains a history of
// it anywhere — no %confid% column exists in the RDS MariaDB and the RDS HTTP
// API has no history endpoint — so there is nothing to backfill and every day
// uncollected is lost permanently. That is why the shape has to be right now:
// the screens that read these tables can be rebuilt from correct data at any
// time, but the data cannot be reconstructed from correct screens.
//
// WHY EVERY ROW CARRIES ITS POSITION. Measured at Hopkinsville 2026-08-05:
// AMR-01/02/04/07 parked together read 0.95–0.97 while AMR-03/05/08 parked
// together read 0.67–0.79. Four robots look healthy and three look sick, and
// it is entirely the two parking areas. Any per-robot figure that does not
// hold location fixed is measuring where the robot spent its shift. A schema
// of (robot, time, confidence) with position "added later" would produce a
// week of data that cannot answer the question the table exists for.
//
// WHY x/y AND NOT A SEGMENT ID. Snapping a sample to a scene edge is a
// READ-time concern, deliberately. Nobody gets spatial binning right on the
// first attempt, and keeping raw coordinates means the binning strategy (grid
// vs. edge-snap vs. per-station) can be rewritten later against data already
// collected. A scene_edge_id column would freeze v1 snap logic into history.
//
// RELOC_STATUS IS STORED, AND ONLY reloc_status = 1 FEEDS STATISTICS.
// This is the load-bearing rule of the whole design and it is why the column
// exists rather than the state being filtered away at write time.
//
//	0 = FAILED    stored, EXCLUDED from statistics
//	1 = SUCCESS   stored, the ONLY state that feeds fleet median,
//	              residual, segment mean/p05
//	2 = RELOCING  never stored — the pose estimate is in flight and the
//	              confidence figure is transient garbage
//	3 = COMPLETED stored, EXCLUDED from statistics (pose is settled but
//	              the operator has not confirmed it)
//
// A robot sitting in FAILED at a charge point would otherwise drag that
// location's baseline down for every healthy robot that passes through,
// corrupting the residual for everyone else — the exact confound the residual
// exists to remove. Keeping the rows and excluding them by flag means the
// samples survive for forensics and the decision stays reversible; filtering
// them at write time would be irreversible and would blind the dataset to the
// failure it was built to catch.
//
// The complement matters just as much: a FAILED sample's confidence NUMBER
// cannot be trusted, but the FACT of the failure can be, completely. That is
// what segment_confidence_daily.reloc_failed_samples counts — "this segment
// produced 14 localization failures this week" is a stronger finding than any
// percentile and requires no faith in the value at all.
//
// reloc_status carries NO DEFAULT, deliberately, while on_task and blocked
// keep DEFAULT FALSE. For a boolean, false is the quiet default. There is no
// quiet value for this enum: defaulting it to 1 would mean any row written
// without the field set silently claims a healthy pose, which is
// "never coalesce absence into zero" wearing a different costume — and the
// optimistic direction is the dangerous one. There is exactly one writer and
// it always has the value, so an unset write should fail rather than lie.
//
// Numbered 77 deliberately. 76 is taken by the lane-occupancy migration on
// the reshuffling-work branch, which is unmerged at the time of writing, so
// this cannot collide with it whichever lands first. Same reasoning as the
// numbering note above v71.
func v77RobotConfidence(tx *sql.Tx) error {
	// robot_confidence_samples and robot_confidence_low share a column list
	// exactly. The low table is a DOUBLE-WRITE at sample time, not a
	// copy-before-drop: it is simpler, and it cannot be missed by a failed
	// job the way a nightly copy could. Raw expires in days; the low-
	// confidence trail is the forensic record and outlives it.
	const sampleColumns = `
		id           BIGSERIAL,
		vehicle_id   TEXT             NOT NULL,
		sampled_at   TIMESTAMPTZ      NOT NULL,
		confidence   DOUBLE PRECISION NOT NULL,
		x            DOUBLE PRECISION NOT NULL,
		y            DOUBLE PRECISION NOT NULL,
		angle        DOUBLE PRECISION NOT NULL,
		station      TEXT             NOT NULL DEFAULT '',
		last_station TEXT             NOT NULL DEFAULT '',
		order_id     BIGINT           NOT NULL DEFAULT 0,
		on_task      BOOLEAN          NOT NULL DEFAULT FALSE,
		blocked      BOOLEAN          NOT NULL DEFAULT FALSE,
		reloc_status SMALLINT         NOT NULL`

	stmts := []string{
		// Daily partitions, dropped by partition. A partition DROP is instant
		// and generates no vacuum work; a DELETE of a week of rows does
		// neither. No PRIMARY KEY: Postgres requires every partition-key
		// column in a unique constraint, and (id, sampled_at) would not
		// constrain anything this table needs constrained.
		`CREATE TABLE IF NOT EXISTS robot_confidence_samples (` + sampleColumns + `
		) PARTITION BY RANGE (sampled_at)`,
		`CREATE INDEX IF NOT EXISTS idx_robot_confidence_samples_vehicle_time
			ON robot_confidence_samples (vehicle_id, sampled_at)`,
		`CREATE INDEX IF NOT EXISTS idx_robot_confidence_samples_time
			ON robot_confidence_samples (sampled_at)`,

		`CREATE TABLE IF NOT EXISTS robot_confidence_low (` + sampleColumns + `
		) PARTITION BY RANGE (sampled_at)`,
		`CREATE INDEX IF NOT EXISTS idx_robot_confidence_low_vehicle_time
			ON robot_confidence_low (vehicle_id, sampled_at)`,
		`CREATE INDEX IF NOT EXISTS idx_robot_confidence_low_time
			ON robot_confidence_low (sampled_at)`,

		// The roll-ups are NOT partitioned and NOT expired. 12 robots × 365 is
		// ~4,400 rows/year and ~400 segments × 365 is ~146,000 rows/year at
		// roughly 18 MB. They are the only thing that can answer "worse than
		// last quarter" once the raw rows behind them are gone.
		//
		// residual is NULLABLE and that is load-bearing: NULL means "below
		// minimum coverage — not enough peer-comparable cells to say", which
		// is the opposite of 0.0 meaning "measured, and exactly average". The
		// distinction must survive all the way to the renderer.
		`CREATE TABLE IF NOT EXISTS robot_confidence_daily (
			day        DATE NOT NULL,
			vehicle_id TEXT NOT NULL,
			residual   DOUBLE PRECISION,
			cells      INTEGER NOT NULL,
			samples    INTEGER NOT NULL,
			mean       DOUBLE PRECISION,
			p05        DOUBLE PRECISION,
			PRIMARY KEY (day, vehicle_id)
		)`,

		// The two failure counts are COUNTS OF EVENTS, not statistics over
		// confidence values, and are the only figures here that need no trust
		// in the number the robot reported.
		//
		// BOTH counts, because one is ambiguous on its own. Fourteen failures
		// by one robot is a robot problem; fourteen failures by six robots is
		// a place problem. That is the same lesson as the residual — a bare
		// aggregate that does not hold its confound fixed ranks the wrong
		// thing — appearing for the third time in this design.
		//
		// mean/p05/min_conf are NULLABLE and that is the point of this table
		// being able to describe its own worst case. A segment whose every
		// sample that day was a localization failure has NO valid reading to
		// average, but it is the most important segment on the floor. Were
		// these NOT NULL the row could not be written at all, and the segment
		// would render as ABSENT — which every reader parses as fine. That is
		// "no data, zero and not applicable must look different"
		// (docs/ui-style-guide.md) failing silently and in the reassuring
		// direction, on the one segment where being wrong costs the most.
		// robot_confidence_daily.residual is nullable for exactly this
		// reason; these three are the same rule applied consistently.
		//
		// NOTE FOR THE ROLL-UP: an aggregate grouped over VALID samples can
		// never emit a row for a segment that has no valid samples. The job
		// must union the valid-sample aggregate with the failed-sample
		// aggregate on (day, area_name, edge_instance), or this case is
		// silently dropped while every other test still passes.
		//
		// edge_instance is resolved by snapping x/y to scene_edges AS THEY
		// WERE ON THAT DAY. A scene re-sync that renames or re-lays segments
		// starts a new series; old rows keep the old identity and are not
		// retro-mapped. That is the right trade — the alternative is
		// rewriting history — but it means a segment's series can end without
		// the segment physically changing.
		`CREATE TABLE IF NOT EXISTS segment_confidence_daily (
			day                  DATE NOT NULL,
			area_name            TEXT NOT NULL,
			edge_instance        TEXT NOT NULL,
			mean                 DOUBLE PRECISION,
			p05                  DOUBLE PRECISION,
			min_conf             DOUBLE PRECISION,
			samples              INTEGER NOT NULL,
			robots               INTEGER NOT NULL,
			reloc_failed_samples INTEGER NOT NULL DEFAULT 0,
			reloc_failed_robots  INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (day, area_name, edge_instance)
		)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v77 robot_confidence: %w", err)
		}
	}
	return nil
}

// v78ConfidenceAreaIDs adds the robot's advanced-area membership to both
// sample tables.
//
// WHY THIS IS URGENT RATHER THAN NICE. SEER publishes confidence as literal
// -0.0 while a robot is inside certain map areas — measured at Springfield
// 2026-08-06, 7.4% of all samples, every one of them inside area "8", with
// the reading recovering to ~0.83 on the first tick outside at unchanged
// speed and unchanged reloc_status. Without this column the raw table cannot
// tell "the plant does not localize here" apart from "this robot is losing
// its position", which are opposite findings with opposite owners. RDS keeps
// no history of area membership and its /scene returns advancedAreaList: [],
// so a tick that lands without it is not recoverable later. Same shape as
// confidence itself: cheap now, impossible afterwards.
//
// NULLABLE, AND NULL MEANS "NOT COLLECTED". Rows written before this
// migration genuinely do not know which area they were taken in, and '{}'
// would claim they were taken outside every area — a measurement that was
// never made, in the reassuring direction. New writes always set the column,
// so NULL marks exactly the pre-migration window and nothing else. This is
// the same NULL-vs-zero rule as robot_confidence_daily.residual, applied to
// a different type.
//
// TEXT[] rather than a delimited string: the value is a list, ids are opaque
// vendor strings, and any separator we picked would be a convention someone
// has to remember and something a future id could contain. Postgres has the
// type; use it.
func v78ConfidenceAreaIDs(tx *sql.Tx) error {
	// ALTER on the partitioned parent cascades to every existing partition,
	// so this is one statement per table regardless of how many days are
	// already on disk.
	for _, t := range []string{"robot_confidence_samples", "robot_confidence_low"} {
		if _, err := tx.Exec(`ALTER TABLE ` + t + ` ADD COLUMN IF NOT EXISTS area_ids TEXT[]`); err != nil {
			return fmt.Errorf("v78 confidence area_ids (%s): %w", t, err)
		}
	}
	return nil
}

// v79ConfidenceMapAndAlarms adds the map hash and the active alarm codes to
// both sample tables.
//
// MAP_MD5 — WHY A PLACE STATISTIC NEEDS TO KNOW WHICH MAP IT WAS TAKEN ON.
// Every per-lane figure in this system is computed by snapping a sample's
// x/y to scene_edges. That is only meaningful if the robot was localizing
// against the same map scene_edges describes, and a fleet is not guaranteed
// to be on one map. Measured at Hopkinsville 2026-08-06: eleven robots on
// Hop_20 and AMR-11 on Hop_21, connected, with RDS reporting
// current_map_invalid and holding it undispatchable. Its samples were being
// stored and would have been snapped against the majority map's geometry —
// a real reading of a real place, attributed to the wrong floor.
//
// The column is what lets the roll-up quarantine those rows instead of
// averaging them in. It cannot be reconstructed afterwards: nothing else
// anywhere records which map a given tick was taken under, and RDS keeps no
// history of it.
//
// ALARM_CODES — THE JOIN THAT DID NOT EXIST. The codes are not new to the
// process; rds.RbkReport.Alarms has been decoded all along and
// fleet.RobotStatus.Alarms populated from it. What was missing was a durable
// row carrying them NEXT TO a reading. Today the only retained copy lives in
// mission_telemetry.robot_alarms_json, attached to mission endpoints, so a
// no-estimate sample cannot be joined to the alarm that accompanied it —
// which is how "reflectors in map not enough" (54018, standing on every
// Springfield robot since the week of 2026-06-08 and naming the exact nine
// zones it means) took two days of archaeology to connect to the readings it
// explains.
//
// NULLABLE, AND NULL MEANS "NOT COLLECTED" — the same rule as v78's
// area_ids and robot_confidence_daily.residual. Rows written before this
// migration genuinely do not know their map or their alarms; '{}' would
// claim the robot was on no map and raising no alarms, both of which are
// measurements nobody made. The writer always sets both, so NULL marks
// exactly the pre-migration window and nothing else.
//
// INTEGER[] rather than a delimited string, for the reason v78 gives about
// TEXT[]: the value is a list, and any separator becomes a convention
// somebody has to remember. Whether a Go slice binds to a Postgres array
// through pgx's database/sql shim is a driver property rather than a
// compile-time one, so both columns are covered by round-trip tests against
// a real server.
func v79ConfidenceMapAndAlarms(tx *sql.Tx) error {
	// ALTER on the partitioned parent cascades to every existing partition.
	for _, t := range []string{"robot_confidence_samples", "robot_confidence_low"} {
		for _, col := range []string{"map_md5 TEXT", "alarm_codes INTEGER[]"} {
			if _, err := tx.Exec(`ALTER TABLE ` + t + ` ADD COLUMN IF NOT EXISTS ` + col); err != nil {
				return fmt.Errorf("v79 confidence %s (%s): %w", col, t, err)
			}
		}
	}
	return nil
}

// v80LaneConfidenceDaily re-keys the per-place aggregate onto the PHYSICAL
// LANE and splits the two populations it was conflating.
//
// THE KEY WAS WRONG, AND IT WAS WRONG BY UP TO A FACTOR OF TWO. scene_edges
// stores one row per direction a robot may drive a lane: most lanes are a
// reciprocal pair, two rows, and some are one-way, one (study S3, 2026-11-14).
// Both rows of a pair have identical geometry, so a sample is exactly as close
// to one as to the other and the winner was float noise: 81.7% of samples had
// a second-best directed edge within 5 cm of the best. Aggregating on the
// directed name therefore split each lane's readings arbitrarily between its
// twins — LM73-LM14 showed 48 readings and LM14-LM73 showed 116, one piece of
// floor — so every n, every percentile and every minimum-sample threshold was
// up to 2x wrong, and a lane could fall below the minimum purely because its
// twin took the samples. On the lane key the residual ambiguity is 23.6%, and
// what is left is genuine junction geometry rather than a coin toss.
//
// The old table is DROPPED rather than migrated. Its rows are not wrong, they
// are at the wrong granularity, and there is no arithmetic that recovers one
// lane's distribution from two arbitrary halves of it. The raw samples are
// retained for 14 days precisely so the aggregates can be rebuilt when the
// binning changes — this is the first time that escape hatch has been needed
// and it is the reason it exists.
//
// TWO POPULATIONS, TWO SETS OF COLUMNS, AND THE SPLIT IS THE POINT.
//
//	p05/p25/p50/p75/p95   over EVERY tick, a no-estimate counted as the zero
//	                      it is. Unconditioned, therefore bandable.
//	mean_good/samples_good over only the ticks that produced a number.
//	                      CONDITIONED — the sample was selected by the very
//	                      thing being measured — therefore never bandable.
//
// Getting this wrong is not theoretical: banding the conditioned mean against
// reflector-area membership scored AUC 0.081, i.e. it predicted the dead
// zones almost perfectly BACKWARDS. Lanes running through a reflector-less
// zone average 0.897 against 0.740 elsewhere, because inside them the robot
// produces a good reading or none at all, so what survives is truncated
// rather than degraded. Both columns exist so the gap between them is
// visible, and the gap is the finding.
//
// FIVE PERCENTILES BECAUSE PERCENTILES DO NOT RE-AGGREGATE. A 14-day p05 is
// not the mean of fourteen daily p05s. Keeping only p05 — which is what
// shipped — means the median is gone for every day already rolled up, and no
// amount of later work recovers it. Five doubles on the cheapest tier in the
// system.
//
// sentinel_* and reloc_failed_* are DIFFERENT FACTS and must not share a
// column: at Springfield the vendor's FAILED state has never once fired in
// 10,997 rows, while the no-estimate sentinel is 7.4% of them.
//
// robots_seen because a lane's statistics are a mix over whichever robots
// drove it, and six robots before a change can be six different robots after
// it. It cannot be added retroactively.
//
// version_id is nullable HERE and made NOT NULL when the map sync lands.
// Nothing accumulates in between: this whole body of work is one deploy.
func v80LaneConfidenceDaily(tx *sql.Tx) error {
	stmts := []string{
		`DROP TABLE IF EXISTS segment_confidence_daily`,

		`CREATE TABLE IF NOT EXISTS lane_confidence_daily (
			day                  DATE NOT NULL,
			area_name            TEXT NOT NULL,
			lane                 TEXT NOT NULL,
			p05                  DOUBLE PRECISION,
			p25                  DOUBLE PRECISION,
			p50                  DOUBLE PRECISION,
			p75                  DOUBLE PRECISION,
			p95                  DOUBLE PRECISION,
			samples              INTEGER NOT NULL,
			mean_good            DOUBLE PRECISION,
			samples_good         INTEGER NOT NULL DEFAULT 0,
			min_conf             DOUBLE PRECISION,
			robots               INTEGER NOT NULL,
			robots_seen          TEXT[],
			sentinel_samples     INTEGER NOT NULL DEFAULT 0,
			sentinel_robots      INTEGER NOT NULL DEFAULT 0,
			reloc_failed_samples INTEGER NOT NULL DEFAULT 0,
			reloc_failed_robots  INTEGER NOT NULL DEFAULT 0,
			map_mismatch_samples INTEGER NOT NULL DEFAULT 0,
			version_id           BIGINT,
			-- THE HISTOGRAM IS WHAT MAKES A WINDOW ANSWERABLE. Percentiles do
			-- not re-aggregate: seven daily p50s cannot be combined into a
			-- weekly p50, which is the same argument that stores five
			-- percentiles instead of one. Summing daily histograms
			-- element-wise does work, so every window the board offers -- 24 h,
			-- 7 d, 30 d, since-last-change -- is a lookup against the permanent
			-- record rather than a re-run of the Go-side snap over raw.
			--
			-- Two of those windows are otherwise IMPOSSIBLE, not merely slow.
			-- Raw is retained fourteen days, so 30 d cannot be served at all
			-- and "since this lane's last geometry change" exceeds fourteen
			-- days for any lane nobody has edited recently.
			--
			-- 51 bins: index 0 is the no-estimate SENTINEL, which is a point
			-- and not a range, and indices 1..50 are genuine readings at width
			-- 0.02 -- chosen so the vendor's 0.30 and 0.80 band edges fall
			-- exactly on bin edges. One structure therefore carries both
			-- populations: the whole array is the all-ticks distribution the
			-- map bands, and the array without index 0 is the conditioned view
			-- the panel shows.
			--
			-- INTEGER[] rather than the SMALLINT[] the plan specified. At the
			-- stated target -- 40 robots on a 2-second poll, 1.728 M readings a
			-- day -- a busy zone's bin exceeds smallint's 32,767 and wraps
			-- silently into a wrong histogram that still renders. Lane rows
			-- would have fitted; area rows would not, and one type for both is
			-- what keeps the merge arithmetic honest. ~204 B on a ~194 B row,
			-- inside the under-100 MB/year budget.
			conf_hist            INTEGER[],
			PRIMARY KEY (day, area_name, lane)
		)`,

		// The robot row gains the same quarantine count. A robot out of step
		// with the fleet's map is a fact about that robot, and at
		// Hopkinsville it was also sitting undispatchable.
		`ALTER TABLE robot_confidence_daily
		   ADD COLUMN IF NOT EXISTS map_mismatch_samples INTEGER NOT NULL DEFAULT 0`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v80 lane_confidence_daily: %w", err)
		}
	}
	return nil
}

// v81SceneVersioning makes a map edit a first-class event.
//
// THE PROBLEM IT SOLVES. Core has never recorded that the scene changed. It
// mirrors RDS's scene into scene_points/scene_edges by DELETING each area and
// re-inserting it, so the previous state is gone before anything reads it,
// and nothing anywhere carries a hash, a version or a date. The consequence
// is the question this whole line of work exists to answer — "I re-routed
// that lane Tuesday, did it help?" — being unanswerable in principle rather
// than merely unimplemented: there is no before.
//
// FOUR TABLES, TWO TRANSPORTS, ONE TIMELINE.
//
// Lanes come from RDS /scene, gated by its scene_md5. Areas and reflectors
// come from the robot's own .smap, gated by the per-robot current_map_md5.
// Two sources, two gates, two clocks — and an engineer who moved a lane and
// re-drew a reflector zone in the same sitting did ONE edit. scene_diffs is
// the row that relates them: both version streams carry diff_id, so "what
// changed on Tuesday" is one join rather than two timelines somebody has to
// align by eye.
//
// SUPERSEDES_ID IS NOT OPTIONAL, AND max_vertex_delta_m IMPLIES IT.
// Movement is measured FROM something, so the column is not well defined
// without naming the predecessor. The same link is what carries a lane's
// history across a rename: the lane key is a sorted endpoint pair, so
// renaming one point changes the key and orphans everything before it. The
// diff log records the rename; this is the chain a query actually walks.
// NULL means "the first version we ever saw", which is a real state and a
// different one from "unchanged".
//
// WHY A LANE VERSION IS NOT A MAP VERSION. Keying the roll-up to the .smap's
// version would break every lane's series whenever any object anywhere in the
// plant moved — at a daily edit cadence, most lanes most days, which is the
// exact property the magnitude column exists to avoid. It is also the wrong
// provenance: the .smap describes a different artifact on a different
// transport from the travel network the lanes live in.
func v81SceneVersioning(tx *sql.Tx) error {
	stmts := []string{
		// One row per OBSERVED edit. Not per authored edit — nobody is typing
		// anything, and two changes between syncs are one row. previous_sync
		// is therefore load-bearing: it is the window inside which the change
		// happened, and without it "when" is unbounded on the early side.
		`CREATE TABLE IF NOT EXISTS scene_diffs (
			id              BIGSERIAL PRIMARY KEY,
			source          TEXT        NOT NULL,
			gate_hash       TEXT        NOT NULL,
			observed_at     TIMESTAMPTZ NOT NULL,
			previous_sync   TIMESTAMPTZ,
			objects_added   INTEGER     NOT NULL DEFAULT 0,
			objects_changed INTEGER     NOT NULL DEFAULT 0,
			objects_removed INTEGER     NOT NULL DEFAULT 0,
			median_delta_m  DOUBLE PRECISION,
			max_delta_m     DOUBLE PRECISION,
			renames         JSONB
		)`,
		`CREATE INDEX IF NOT EXISTS idx_scene_diffs_observed ON scene_diffs(observed_at DESC)`,

		// Per-lane geometry versions, derived from scene_edges.
		//
		// twins_agree records whether the lane's two directed rows still
		// mirror (a one-way lane has one row, nothing to mirror). Every
		// Springfield pair did on 2026-08-06, including their Bezier handles
		// (the scene has grown since; not measured again), so lane grain is
		// safe — and this is what makes the day it stops being safe a query
		// rather than a surprise.
		`CREATE TABLE IF NOT EXISTS scene_lane_versions (
			id                 BIGSERIAL PRIMARY KEY,
			area_name          TEXT NOT NULL,
			lane               TEXT NOT NULL,
			shape_hash         TEXT NOT NULL,
			def_hash           TEXT NOT NULL,
			-- The geometry itself, in canonical direction. A version row that
			-- cannot reproduce the shape it versions cannot answer "how was
			-- this before we touched it", which is one of the four questions
			-- this table exists for; and max_vertex_delta_m is measured FROM
			-- it, so without it the magnitude is only computable at the
			-- instant of the sync and never again. ~100 bytes a row.
			shape              JSONB NOT NULL,
			directed_rows      SMALLINT NOT NULL,
			twins_agree        BOOLEAN NOT NULL DEFAULT TRUE,
			disagreement       TEXT NOT NULL DEFAULT '',
			max_vertex_delta_m DOUBLE PRECISION,
			supersedes_id      BIGINT REFERENCES scene_lane_versions(id),
			diff_id            BIGINT NOT NULL REFERENCES scene_diffs(id),
			valid_from         TIMESTAMPTZ NOT NULL,
			valid_to           TIMESTAMPTZ
		)`,
		// The lookup the roll-up makes per sample: which version was in force
		// on this lane at this instant.
		`CREATE INDEX IF NOT EXISTS idx_scene_lane_versions_current
		   ON scene_lane_versions(area_name, lane, valid_from DESC)`,
		// At most one open version per lane. A second one means a sync wrote
		// a version without closing its predecessor, which would make the
		// temporal lookup ambiguous and is not a state to discover later.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_scene_lane_versions_one_open
		   ON scene_lane_versions(area_name, lane) WHERE valid_to IS NULL`,

		// The .smap archive. BYTEA of gzipped bytes rather than JSONB: this
		// is never queried into — the parsed tables are what queries read —
		// and JSONB stores per-object keys undeduplicated across 264,588
		// scan points, so it would be larger than the text it replaced and
		// cost a parse on every insert. Measured: 7.31 MB of .smap gzips to
		// 1.11 MB.
		//
		// The scan cloud is a SEPARATE column because it is 85-87% of the
		// bytes and the least likely thing anyone asks for. Everything else
		// — areas, reflectors, points, curves, annotation lines — is about
		// 1 MB gzipped at the 5x map, which is a complete history for ~365
		// MB a year. Ageing the cloud out on its own is what makes the byte
		// cap govern the residue instead of the record.
		`CREATE TABLE IF NOT EXISTS scene_map_versions (
			id            BIGSERIAL PRIMARY KEY,
			map_name      TEXT        NOT NULL,
			content_sha   TEXT        NOT NULL,
			map_md5       TEXT        NOT NULL DEFAULT '',
			source_robot  TEXT        NOT NULL DEFAULT '',
			body_gz       BYTEA,
			scan_cloud_gz BYTEA,
			raw_bytes     BIGINT      NOT NULL DEFAULT 0,
			synced_at     TIMESTAMPTZ NOT NULL,
			superseded_at TIMESTAMPTZ,
			diff_id       BIGINT REFERENCES scene_diffs(id),
			UNIQUE (map_name, content_sha)
		)`,

		// Areas, temporally versioned. class_name is the column that replaces
		// reflector_count as the thing anything renders from: measured, the
		// count of reflectors inside a zone has NO predictive power over its
		// no-estimate rate and the sign runs backwards, while every
		// ReflectorArea carrying traffic loses 23-71% of its readings and
		// neither LocConfigArea loses any.
		//
		// reflector_count is still stored — one integer, the input to any
		// future coverage work, and "this declared reflector zone contains
		// zero reflectors" is the most actionable sentence this project has
		// produced. It must not drive a mark, a badge or a band.
		`CREATE TABLE IF NOT EXISTS scene_areas (
			id                 BIGSERIAL PRIMARY KEY,
			area_name          TEXT NOT NULL,
			class_name         TEXT NOT NULL,
			polygon            JSONB NOT NULL,
			reflector_count    INTEGER NOT NULL DEFAULT 0,
			color_pen          BIGINT,
			color_brush        BIGINT,
			properties         JSONB,
			shape_hash         TEXT NOT NULL,
			def_hash           TEXT NOT NULL,
			max_vertex_delta_m DOUBLE PRECISION,
			supersedes_id      BIGINT REFERENCES scene_areas(id),
			diff_id            BIGINT NOT NULL REFERENCES scene_diffs(id),
			map_version_id     BIGINT REFERENCES scene_map_versions(id),
			valid_from         TIMESTAMPTZ NOT NULL,
			valid_to           TIMESTAMPTZ
		)`,
		`CREATE INDEX IF NOT EXISTS idx_scene_areas_current
		   ON scene_areas(area_name, valid_from DESC)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_scene_areas_one_open
		   ON scene_areas(area_name) WHERE valid_to IS NULL`,

		// Reflectors, temporally versioned. Identity is the position itself:
		// the vendor gives them no id, and the index in the list is not
		// stable across edits.
		//
		// width is NULLABLE and that is the point — three of Springfield's
		// seventy-one carry no width at all, and 0.0 would claim a
		// zero-width reflector, a measurement nobody made.
		`CREATE TABLE IF NOT EXISTS scene_reflectors (
			id             BIGSERIAL PRIMARY KEY,
			kind           TEXT NOT NULL,
			x              DOUBLE PRECISION NOT NULL,
			y              DOUBLE PRECISION NOT NULL,
			width          DOUBLE PRECISION,
			shape_hash     TEXT NOT NULL,
			supersedes_id  BIGINT REFERENCES scene_reflectors(id),
			diff_id        BIGINT NOT NULL REFERENCES scene_diffs(id),
			map_version_id BIGINT REFERENCES scene_map_versions(id),
			valid_from     TIMESTAMPTZ NOT NULL,
			valid_to       TIMESTAMPTZ
		)`,
		`CREATE INDEX IF NOT EXISTS idx_scene_reflectors_current
		   ON scene_reflectors(shape_hash, valid_from DESC)`,

		// The roll-up's link to the geometry it described, and the key change
		// that goes with it.
		//
		// WHY THE DAY IS NO LONGER THE GRAIN. Maps are edited close to daily,
		// so an edit at 14:00 Tuesday produces one Tuesday row mixing six
		// hours of old geometry with ten of new — a blend presented as a
		// measurement, undetectable by any reader. Keying on the version
		// splits that into two rows, each describing one geometry, and the
		// day a lane changed becomes the day it is most readable rather than
		// least.
		//
		// A REAL PRIMARY KEY, because version_id is NOT NULL, because there
		// is no such thing as a reading on a lane with no geometry.
		//
		// An earlier cut of this made version_id nullable and reached for two
		// partial unique indexes to cover it. That was a bandaid over a
		// conflation: a lane's FIRST version was being stamped valid_from =
		// <sync time>, which claims the lane came into existence the moment
		// Core happened to look, leaving every reading taken before that
		// instant unversioned. The fix is at the version, not at the index —
		// a first version opens at -infinity, an open lower bound meaning
		// "the earliest geometry we know of, and we cannot say when it
		// began". Provenance is not lost: when we first SAW it is on the diff
		// row the version points at. valid_from is when it BEGAN; those are
		// two different facts and treating them as one is what produced the
		// nullable column.
		//
		// A lane that has NEVER been versioned is a different matter and is
		// handled where it belongs — the roll-up quarantines those samples
		// and counts them, because "the scene sync has never run" is a defect
		// to surface, not a NULL to carry in a key.
		//
		// A CONSTRAINT GETS ITS OWN STATEMENT. IT MAY NEVER RIDE ON
		// `ADD COLUMN IF NOT EXISTS`.
		//
		// This is the general rule and it was learned here. v80 above creates
		// lane_confidence_daily with a bare `version_id BIGINT`, so by the time
		// this migration runs the column ALWAYS exists — and Postgres skips the
		// whole ADD COLUMN subcommand when it does, silently including any
		// REFERENCES / CHECK / UNIQUE clause riding on it. This statement used
		// to read `ADD COLUMN IF NOT EXISTS version_id BIGINT REFERENCES
		// scene_lane_versions(id)`, which meant the foreign key was never
		// created on any database, while the SET NOT NULL below — a separate
		// statement — applied normally. The column looked constrained in the
		// migration and in every document, and was not.
		//
		// Nothing caught it because internal/schemadump compared two databases
		// against EACH OTHER: both were built through this same migration, so
		// both were wrong in the same way and they converged. A guard that
		// compares a thing to itself cannot see a property both copies lack.
		//
		// DROP-then-ADD rather than a bare ADD, because Postgres has no
		// `ADD CONSTRAINT IF NOT EXISTS` and this migration must stay
		// re-runnable against a database that already carries the constraint —
		// the same shape the primary key below uses, for the same reason.
		`ALTER TABLE lane_confidence_daily
		   ADD COLUMN IF NOT EXISTS version_id BIGINT`,
		`DELETE FROM lane_confidence_daily WHERE version_id IS NULL`,
		`ALTER TABLE lane_confidence_daily ALTER COLUMN version_id SET NOT NULL`,
		`ALTER TABLE lane_confidence_daily
		   DROP CONSTRAINT IF EXISTS lane_confidence_daily_version_id_fkey`,
		`ALTER TABLE lane_confidence_daily
		   ADD CONSTRAINT lane_confidence_daily_version_id_fkey
		   FOREIGN KEY (version_id) REFERENCES scene_lane_versions(id)`,
		`ALTER TABLE lane_confidence_daily DROP CONSTRAINT IF EXISTS lane_confidence_daily_pkey`,
		`ALTER TABLE lane_confidence_daily
		   ADD CONSTRAINT lane_confidence_daily_pkey
		   PRIMARY KEY (day, area_name, lane, version_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v81 scene versioning: %w", err)
		}
	}
	return nil
}

// v82AreaAndPlantDaily adds the two aggregates the lane roll-up cannot hold.
//
// ── plant_confidence_daily: the counts that have no lane key ────────────────
//
// THIS IS A ONE-WAY DOOR AND IT WAS STANDING OPEN. Four of the roll-up's
// diagnostic counts reached a log line and nothing else: orphans,
// unkeyable_edges, unkeyable_samples and unversioned_samples. The raw samples
// behind them expire at 14 days, so "was the plant like this in August" was
// unanswerable by construction after a fortnight — and these are exactly the
// numbers that say whether a quiet day was quiet or was broken.
//
// They cannot live on lane_confidence_daily, and the reason is not
// convenience: a sample counted here is one that HAS NO LANE. An unkeyable
// edge has no lane key by definition, an orphan snapped to nothing, and an
// unversioned reading has no geometry to attribute to. A per-lane table cannot
// hold a fact about the absence of a lane. So the grain is the plant-day.
//
// unattributed_samples is new, and it closes a hole nothing had named: the
// roll-up returns early on any reloc_status that is neither 0 nor 1, counting
// it nowhere. State 3 is stored at both plants. A sample that is read, snapped
// cleanly, on the right map, on a versioned lane, and then simply vanishes
// from every total is the silent-drop defect this whole branch exists to
// remove, sitting inside the code that removes it.
//
// ── area_confidence_daily: one reading, many zones ─────────────────────────
//
// ONE-TO-MANY, AND THE COLUMN TOTALS DO NOT SUM TO THE PLANT. SEER areas
// overlap by design, so a reading inside two zones is counted in both. Adding
// this table's `samples` across rows does not give the day's sample count and
// nothing may present it as though it does — the same class of error as
// summing a percentage.
//
// ATTRIBUTION COMES FROM THE ROBOT, NOT FROM THE POLYGONS. rbk_report.area_ids
// is the vendor's own answer to "which zones is this robot in", collected per
// sample since v78. Re-deriving it by point-in-polygon would be Core computing
// where the robot WAS while the robot reported where it THOUGHT it was — and
// on a localization dashboard the second is the one that explains the reading.
// It also cannot drift from the map the robot is actually running.
//
// class_name is denormalised onto the row on purpose. It is the field measured
// to predict anything — every ReflectorArea carrying traffic loses 23-71% of
// its readings and neither LocConfigArea loses any — and a row that cannot say
// what kind of zone it describes forces every reader back through a temporal
// join to scene_areas to learn the one thing that matters. Empty when the map
// sync has not run, which is a real state and different from a zone with no
// class.
//
// The two populations split exactly as they do on the lane row, for exactly
// the same reason: p05-p95 over every tick with a no-estimate counted as the
// zero it is, mean_good over only the ticks that produced a number. Banding
// the conditioned mean against reflector-area membership scored AUC 0.081 —
// almost perfectly backwards — and this is the table where that mistake is
// most tempting, because the zone IS the reflector-area membership.
func v82AreaAndPlantDaily(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS plant_confidence_daily (
			day                  DATE PRIMARY KEY,
			samples_read         BIGINT  NOT NULL DEFAULT 0,
			orphan_samples       BIGINT  NOT NULL DEFAULT 0,
			unkeyable_edges      INTEGER NOT NULL DEFAULT 0,
			unkeyable_samples    BIGINT  NOT NULL DEFAULT 0,
			unversioned_samples  BIGINT  NOT NULL DEFAULT 0,
			map_mismatch_samples BIGINT  NOT NULL DEFAULT 0,
			unattributed_samples BIGINT  NOT NULL DEFAULT 0,
			robot_rows           INTEGER NOT NULL DEFAULT 0,
			lane_rows            INTEGER NOT NULL DEFAULT 0,
			area_rows            INTEGER NOT NULL DEFAULT 0,
			residuals_null       INTEGER NOT NULL DEFAULT 0,
			lanes_fail_only      INTEGER NOT NULL DEFAULT 0
		)`,

		`CREATE TABLE IF NOT EXISTS area_confidence_daily (
			day              DATE NOT NULL,
			area_name        TEXT NOT NULL,
			class_name       TEXT NOT NULL DEFAULT '',
			p05              DOUBLE PRECISION,
			p25              DOUBLE PRECISION,
			p50              DOUBLE PRECISION,
			p75              DOUBLE PRECISION,
			p95              DOUBLE PRECISION,
			samples          INTEGER NOT NULL,
			mean_good        DOUBLE PRECISION,
			samples_good     INTEGER NOT NULL DEFAULT 0,
			min_conf         DOUBLE PRECISION,
			robots           INTEGER NOT NULL,
			robots_seen      TEXT[],
			sentinel_samples INTEGER NOT NULL DEFAULT 0,
			sentinel_robots  INTEGER NOT NULL DEFAULT 0,
			-- Same structure as lane_confidence_daily.conf_hist, and the same
			-- reason: a zone's 30-day window has to come from the permanent
			-- record. See v80 for the bin layout and the INTEGER[] argument --
			-- the area row is the one that would have overflowed smallint.
			conf_hist        INTEGER[],
			PRIMARY KEY (day, area_name)
		)`,
		// The page reads "worst zones on this day" and "this zone over time".
		`CREATE INDEX IF NOT EXISTS idx_area_confidence_daily_area
		   ON area_confidence_daily(area_name, day DESC)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v82 area and plant daily: %w", err)
		}
	}
	return nil
}

// v83LaneRobotConfidenceDaily adds the per-lane-per-robot grain the map needs to
// filter by AMR.
//
// lane_confidence_daily (v80) merges every robot that drove a lane into one
// histogram, and that merge is irreducible: once summed you cannot pull one
// robot's readings back out. So "?robot=AMR-06" is unanswerable from it — the
// robots_seen column records WHO drove the lane, not HOW each did. This table
// carries the same grain as lane_confidence_daily plus vehicle_id, so a robot
// filter is a WHERE clause rather than a re-snap over expiring raw.
//
// SAME COLUMNS, SAME POPULATION, SAME RETENTION as lane_confidence_daily. The
// per-lane roll-up already excludes orphan/unkeyable/unversioned samples, and
// this grain inherits that scoping — it is a finer cut of the same conditioned
// set, not a re-derivation of the robot's own (unconditioned) figure. Kept
// forever alongside the other daily aggregates: at ~12 robots x ~212 lanes it
// is ~470-680 rows/day at Springfield, ~25 MB/year, and it is the only thing
// that can answer "where did AMR-12 struggle last quarter" once raw expires.
//
// version_id is NOT NULL and the FK is declared inline, because this table is
// new: it does not carry the nullable-version history that made v80+v81 a
// two-step add/drop/constraint dance on lane_confidence_daily.
func v83LaneRobotConfidenceDaily(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS lane_robot_confidence_daily (
			day                  DATE NOT NULL,
			area_name            TEXT NOT NULL,
			lane                 TEXT NOT NULL,
			vehicle_id           TEXT NOT NULL,
			p05                  DOUBLE PRECISION,
			p25                  DOUBLE PRECISION,
			p50                  DOUBLE PRECISION,
			p75                  DOUBLE PRECISION,
			p95                  DOUBLE PRECISION,
			samples              INTEGER NOT NULL,
			mean_good            DOUBLE PRECISION,
			samples_good         INTEGER NOT NULL DEFAULT 0,
			min_conf             DOUBLE PRECISION,
			sentinel_samples     INTEGER NOT NULL DEFAULT 0,
			version_id           BIGINT NOT NULL REFERENCES scene_lane_versions(id),
			conf_hist            INTEGER[],
			PRIMARY KEY (day, area_name, lane, version_id, vehicle_id)
		)`,
		// The completion marker records what a run did. A day rolled up with
		// the per-robot grain populated is a different fact from one that was
		// not, and weeks later — once raw has expired — the marker is the only
		// way to tell. Same column the other row counts have.
		`ALTER TABLE plant_confidence_daily
		   ADD COLUMN IF NOT EXISTS lane_robot_rows INTEGER NOT NULL DEFAULT 0`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v83 lane_robot_confidence_daily: %w", err)
		}
	}
	return nil
}

// v94BinUOPDeltaDaily creates the permanent daily roll-up of the raw delta
// stream and backfills it from every bin_uop_audit delta row still present.
//
// THE GRAIN: (day, bin_id, epoch_seq, payload_code, reason, actor) — one row
// per binding per day per counter cause. reason stays IN the key because
// capture_reduction and consume_tick are different physical events (a pull
// vs a decrement), not two spellings of one; actor (not station) because
// station is empty on all delta rows while actor carries the Edge station.
// min_uop and crossings make a negative day visible in the aggregate without
// re-reading the raw rows.
//
// NO RETENTION ON THIS TABLE, EVER. Owner decision D3 accepted the growth:
// ~10 rows/day at current volume. This table IS the "how parts moved" answer
// once P4 (D6) starts deleting the raw delta rows at 90 days — bounding it
// would remove the only permanent record of daily part flow.
//
// epoch_seq is derived, not stored on the raw rows: the same bump-count
// window the v93 backfill uses (count(*) FILTER (WHERE op = ANY(bumps))
// OVER (PARTITION BY bin_id ORDER BY id)), verified against 8,202
// independently-recorded epoch values — a single constant offset per bin,
// no gaps. Deltas before a bin's first bump op land in epoch_seq 0, which
// is correct: they predate any binding and their roll-up must not be folded
// into epoch 1.
//
// THE BACKFILL rolls up every raw delta row still present at migration
// time. Rows older than P4's 90-day window that have already been deleted
// (there are none yet — P4 lands after this, in this same wave) would be
// gone; the deployment order guarantees the backfill runs against the
// complete raw history exactly once. Re-derivable by design: the roll-up
// is a pure aggregate of the raw stream, so a TRUNCATE + re-run against
// the still-present raw rows reproduces it (and the daily job, below, is
// idempotent per day via ON CONFLICT DO UPDATE).
//
// ledgerSQL rewrites the OLD ledger table name in a migration's SQL to whatever
// the table is called on this database right now.
//
// A migration body is not run only once in chain order. The v93 and v94 tests
// delete a migration's schema_migrations row and re-open, forcing a re-apply
// against a database that is already at HEAD — and after v95 that database
// calls the table bin_uop_ledger, so every statement naming bin_uop_audit fails
// with "relation does not exist". CI caught exactly this; the pre-push gate
// could not, because it does not run the docker suites.
//
// The substring rewrite covers the index names too (idx_bin_uop_audit_* becomes
// idx_bin_uop_ledger_*), which is why it is a rewrite rather than a format
// argument threaded through the twelve sites in v93 alone.
//
// Migrations written from here on should use the CURRENT name directly and will
// not need this. It exists for the ones written before the rename.
func ledgerSQL(tx *sql.Tx, query string) string {
	if schema.TableExists(tx, "bin_uop_ledger") {
		return strings.ReplaceAll(query, "bin_uop_audit", "bin_uop_ledger")
	}
	return query
}

// binUOPLedgerTableExists and binUOPLedgerColumnExists answer for the bin UOP
// ledger under EITHER name.
//
// Postconditions are re-verified on every boot, not just when their own
// migration runs, so v17/v28/v37 are still checked long after v95 has renamed
// the table out from under them. Without this, a fully-migrated database would
// report three historical migrations as failing their postconditions — which is
// the signal an operator is supposed to trust.
func binUOPLedgerTableExists(q schema.Querier) bool {
	return schema.TableExists(q, "bin_uop_ledger") || schema.TableExists(q, "bin_uop_audit")
}

func binUOPLedgerColumnExists(q schema.Querier, column string) bool {
	if schema.TableExists(q, "bin_uop_ledger") {
		return schema.ColumnExists(q, "bin_uop_ledger", column)
	}
	return schema.ColumnExists(q, "bin_uop_audit", column)
}

// v95RenameBinUOPLedger renames bin_uop_audit to bin_uop_ledger.
//
// The name stopped matching the behaviour a long time ago. The table holds
// every APPLIED delta with its before/after totals — that is a ledger, and it
// is read as one by eight files: the daily roll-up, the cycle-time analytics,
// ledger_integrity's seven queries, delta_integrity, footprint, and the audit
// page. "Audit" reads as archival, which is why nobody looked at what querying
// it cost until it turned up as the largest single consumer of database work in
// the system.
//
// bin_uop_exception keeps its name and the `audit` PACKAGE keeps its name:
// exceptions really are the audit trail, and the package still owns them.
//
// RENAME IS METADATA-ONLY in Postgres — no rewrite of the 165 MB, no lock held
// for longer than the catalogue update, and the indexes and sequence follow.
// They are renamed explicitly anyway so a DBA reading \d does not find five
// indexes named after a table that no longer exists.
//
// ROLLBACK: a pre-v95 binary queries bin_uop_audit and gets "relation does not
// exist" on every read AND every write of the delta path, so this is a
// forward-only migration in practice. That is the same class as any rename and
// the reason it ships alone rather than riding with behaviour changes.
func v95RenameBinUOPLedger(tx *sql.Tx) error {
	stmts := []string{
		`ALTER TABLE IF EXISTS bin_uop_audit RENAME TO bin_uop_ledger`,
		`ALTER INDEX IF EXISTS bin_uop_audit_pkey RENAME TO bin_uop_ledger_pkey`,
		`ALTER INDEX IF EXISTS idx_bin_uop_audit_bin_time RENAME TO idx_bin_uop_ledger_bin_time`,
		`ALTER INDEX IF EXISTS idx_bin_uop_audit_op RENAME TO idx_bin_uop_ledger_op`,
		`ALTER INDEX IF EXISTS idx_bin_uop_audit_op_time RENAME TO idx_bin_uop_ledger_op_time`,
		`ALTER INDEX IF EXISTS idx_bin_uop_audit_loader RENAME TO idx_bin_uop_ledger_loader`,
		`ALTER SEQUENCE IF EXISTS bin_uop_audit_id_seq RENAME TO bin_uop_ledger_id_seq`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("v95 rename bin_uop_ledger: %q: %w", stmt, err)
		}
	}
	return nil
}

// ROLLBACK: same doctrine as v93 — a pre-v94 binary never reads or writes
// the table; it sits inert. Dropping it destroys the backfill.
func v94BinUOPDeltaDaily(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS bin_uop_delta_daily (
			day          DATE   NOT NULL,
			bin_id       BIGINT NOT NULL,
			epoch_seq    BIGINT NOT NULL,
			payload_code TEXT   NOT NULL DEFAULT '',
			reason       TEXT   NOT NULL DEFAULT '',
			actor        TEXT   NOT NULL DEFAULT '',
			ticks        INTEGER NOT NULL,
			consumed     INTEGER NOT NULL,
			added        INTEGER NOT NULL,
			first_uop    INTEGER,
			last_uop     INTEGER,
			min_uop      INTEGER,
			crossings    INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (day, bin_id, epoch_seq, payload_code, reason, actor)
		)`,
		// The daily job's write path: it re-aggregates a whole day and upserts,
		// so the PK alone serves it. A plant-local-day scan ("show me the flow
		// for July") is served by the PK's leading day column.
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v94 bin_uop_delta_daily: %w", err)
		}
	}
	// Idempotent under the self-heal re-run, same doctrine as v93: the
	// backfill is a pure aggregate, so wipe-and-rederive beats duplicates.
	if _, err := tx.Exec(`TRUNCATE bin_uop_delta_daily`); err != nil {
		return fmt.Errorf("v94 bin_uop_delta_daily truncate: %w", err)
	}
	bumps := pgTextArraySQL(bumpOpsForBackfill)
	// The inner window computes epoch_seq over the WHOLE audit stream — the
	// op filter must sit OUTSIDE the window or the count is wrong (same trap
	// v93's backfill documents). delta and reason live in metadata jsonb, not
	// columns — the applier has always written them there
	// (uop/applier.go:458). first/last_uop need order, not min/max:
	// array_agg ordered by id, first and last element — Postgres has no
	// first()/last() aggregates.
	if _, err := tx.Exec(ledgerSQL(tx, `INSERT INTO bin_uop_delta_daily
		(day, bin_id, epoch_seq, payload_code, reason, actor,
		 ticks, consumed, added, first_uop, last_uop, min_uop, crossings)
	SELECT (w.applied_at AT TIME ZONE 'UTC')::date, w.bin_id, w.epoch_seq,
	       w.payload_code,
	       COALESCE(w.metadata->>'reason', ''), w.actor,
	       count(*)::int,
	       COALESCE(sum(-(w.metadata->>'delta')::int) FILTER (WHERE (w.metadata->>'delta')::int < 0), 0)::int,
	       COALESCE(sum((w.metadata->>'delta')::int)  FILTER (WHERE (w.metadata->>'delta')::int > 0), 0)::int,
	       (array_agg(w.before_uop ORDER BY w.id))[1],
	       (array_agg(w.after_uop ORDER BY w.id))[array_upper(array_agg(w.after_uop ORDER BY w.id), 1)],
	       min(w.after_uop),
	       count(*) FILTER (WHERE w.before_uop >= 0 AND w.after_uop < 0)::int
	FROM (
	    SELECT a.id, a.op, a.bin_id, a.applied_at, a.before_uop, a.after_uop,
	           a.payload_code, a.actor, a.metadata,
	           count(*) FILTER (WHERE a.op = ANY(`+bumps+`)) OVER (
		       PARTITION BY a.bin_id ORDER BY a.id ROWS UNBOUNDED PRECEDING) AS epoch_seq
	    FROM bin_uop_audit a
	) w
	WHERE w.op = 'bin_uop_delta'
	GROUP BY 1, 2, 3, 4, 5, 6`)); err != nil {
		return fmt.Errorf("v94 backfill: %w", err)
	}
	return nil
}

// v93BinUOPException creates the permanent exceptions ledger and backfills it
// from bin_uop_audit in the same transaction.
//
// WHY A TABLE, WHEN EVERY ROW IS DERIVABLE FROM bin_uop_audit TODAY. Because
// "today" is doing the work in that sentence. The raw delta stream carries
// ~7,000 rows/day to capture ~140 exception-worthy events (3.6 of them negative
// crossings), and P4 (D6) starts deleting it at 90 days in this same wave.
// Once it does, every crossing older than the window stops being derivable —
// including the still-open ones, the exact rows OpenNegativeBins dates. The
// owner ruling (D2) is that this class is durable: how parts moved, and where
// the negatives are. This table IS that ruling, materialized.
//
// NO RETENTION ON THIS TABLE, EVER. The measured volume is ~140 rows/day,
// ~10 MB/year — the system currently spends ~7,000 raw rows/day to capture
// those 140, so bounding this table to save space would discard the cheap half
// and save nothing. If bounding is ever genuinely wanted, bound the two
// DIAGNOSTIC kinds (stale_epoch, payload_mismatch — 97% of the rows); NEVER
// the negative crossings, which are 3.6/day and are the durable question.
//
// THE FOUR KINDS, and why exactly these:
//   - negative_crossing — before_uop >= 0 AND after_uop < 0 on an applied
//     delta. The crossing, not the continuation: a bin going further negative
//     is the same excursion. deepest_uop/recovered_at carry the excursion's
//     shape (filled in by the readers; the event-time writer records the
//     crossing itself).
//   - stale_epoch — a delta dropped for carrying a retired generation.
//   - payload_mismatch — a delta dropped for naming the wrong payload.
//   - boundary — an epoch-bump op (EpochBumpOps): the row that starts a new
//     binding. The roll-up grain (P3) needs it, and it makes the exceptions
//     timeline self-contained: a crossing reads differently directly after a
//     release boundary than in the middle of a binding.
//
// epoch_seq is the per-bin binding ordinal (see EpochBumpOps), computed at
// write time by the same count-up-the-bump-rows window the backfill uses, so
// P3's daily roll-up can join this table and the raw stream on one key.
//
// THE BACKFILL is the NegativeExcursions logic (store/bins/ledger_integrity.go)
// run once with since = -infinity, plus the two drop kinds and the boundary
// ops, straight from bin_uop_audit while the raw rows still exist. It must run
// in THIS migration, not a background job: P4's first purge is the deadline,
// and every day between deploy and backfill would be a day the derived history
// silently disagrees with the raw one.
//
// ROLLBACK: a pre-v93 binary against this table simply never reads or writes
// it (the applier writer and the repointed readers arrive in the same change);
// the table sits inert. Dropping it would destroy the backfill, which is the
// one thing this wave is not allowed to lose.
func v93BinUOPException(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS bin_uop_exception (
			id           BIGSERIAL PRIMARY KEY,
			kind         TEXT   NOT NULL,     -- negative_crossing | stale_epoch | payload_mismatch | boundary
			bin_id       BIGINT NOT NULL,
			payload_code TEXT   NOT NULL DEFAULT '',
			actor        TEXT   NOT NULL DEFAULT '',
			epoch_seq    BIGINT,
			occurred_at  TIMESTAMPTZ NOT NULL,
			before_uop   INTEGER,
			after_uop    INTEGER,
			deepest_uop  INTEGER,
			recovered_at TIMESTAMPTZ,
			op           TEXT NOT NULL,
			detail       JSONB
		)`,
		`CREATE INDEX IF NOT EXISTS idx_bin_uop_exception_occurred ON bin_uop_exception (occurred_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_bin_uop_exception_bin ON bin_uop_exception (bin_id, occurred_at DESC)`,
		// The open-exceptions reader: partial, because the question it serves
		// ("which crossings never recovered?") is structurally about the NULL
		// tail and every recovered row is dead weight in that index forever.
		`CREATE INDEX IF NOT EXISTS idx_bin_uop_exception_open ON bin_uop_exception (kind, occurred_at DESC) WHERE recovered_at IS NULL`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v93 bin_uop_exception: %w", err)
		}
	}

	// The backfill must be idempotent under the self-heal re-run (verify fails
	// → v93 executes again): TRUNCATE + re-derive, never duplicate. On the two
	// normal paths this is a no-op — first run creates an empty table; a re-run
	// after the table was dropped recreates an empty one. The only case where
	// the truncate wipes anything is a lost schema_migrations row with the
	// table intact, and there wipe-and-rederive is still the correct answer:
	// duplicated crossings would double the very history this table exists to
	// keep. (Post-P4 caveat: exception rows whose raw twins have aged out of
	// bin_uop_audit are not re-derivable — but that scenario requires both a
	// corrupted schema_migrations AND a completed purge, and the alternative
	// silently duplicates history in ordinary operation.)
	if _, err := tx.Exec(`TRUNCATE bin_uop_exception`); err != nil {
		return fmt.Errorf("v93 bin_uop_exception truncate: %w", err)
	}

	// bumps is the bump-op set as a quoted Postgres array literal, built once
	// and concatenated into the three statements below. (A $n parameter would
	// be cleaner, but the count(*) FILTER ... OVER window needs the set inside
	// the window's own expression, and keeping all three statements literal
	// means they replay verbatim from a pg_dump.)
	bumps := pgTextArraySQL(bumpOpsForBackfill)

	// Backfill part 1 — negative crossings, with deepest/recovered computed
	// the same way NegativeExcursions computes them (min after_uop until the
	// bin next reads >= 0; recovered_at = that next >= 0 read, NULL when the
	// excursion is still open at backfill time). epoch_seq via the bump-count
	// window shared with P3: bumps up to and INCLUDING this row (the bump row
	// itself is its own boundary start).
	if _, err := tx.Exec(ledgerSQL(tx, `INSERT INTO bin_uop_exception
		(kind, bin_id, payload_code, actor, epoch_seq, occurred_at, before_uop, after_uop,
		 deepest_uop, recovered_at, op, detail)
	SELECT 'negative_crossing', c.bin_id,
	       COALESCE(NULLIF(c.payload_code,''), b.payload_code, ''),
	       c.actor, c.epoch_seq, c.applied_at, c.before_uop, c.after_uop,
	       COALESCE((SELECT MIN(d.after_uop) FROM bin_uop_audit d
	                 WHERE d.bin_id = c.bin_id AND d.applied_at >= c.applied_at
	                   AND d.applied_at < COALESCE((SELECT MIN(r.applied_at) FROM bin_uop_audit r
	                                                WHERE r.bin_id = c.bin_id
	                                                  AND r.applied_at > c.applied_at
	                                                  AND r.after_uop >= 0), 'infinity')), c.after_uop),
	       (SELECT MIN(r.applied_at) FROM bin_uop_audit r
	        WHERE r.bin_id = c.bin_id AND r.applied_at > c.applied_at AND r.after_uop >= 0),
	       c.op, NULL
	FROM (
	    SELECT w.id, w.bin_id, w.applied_at, w.before_uop, w.after_uop, w.op, w.actor,
	           w.payload_code,
	           count(*) FILTER (WHERE w.op = ANY(`+bumps+`)) OVER (
	               PARTITION BY w.bin_id ORDER BY w.id ROWS UNBOUNDED PRECEDING) AS epoch_seq
	    FROM bin_uop_audit w
	) c
	LEFT JOIN bins b ON b.id = c.bin_id
	WHERE c.before_uop IS NOT NULL
	  AND c.before_uop >= 0
	  AND c.after_uop < 0
	ORDER BY c.id`)); err != nil {
		return fmt.Errorf("v93 backfill crossings: %w", err)
	}

	// Backfill part 2 — the two drop kinds, one row per dropped delta, with
	// the dropped quantity preserved in detail exactly as the applier's
	// metadata column carries it (metadata is already jsonb; detail takes it
	// verbatim). The window runs over the WHOLE audit stream so the count
	// matches part 1's numbering; the drop predicate applies outside it.
	if _, err := tx.Exec(ledgerSQL(tx, `INSERT INTO bin_uop_exception
		(kind, bin_id, payload_code, actor, epoch_seq, occurred_at, before_uop, after_uop, op, detail)
	SELECT CASE a.op WHEN 'stale_epoch_dropped' THEN 'stale_epoch'
	                 ELSE 'payload_mismatch' END,
	       a.bin_id, a.payload_code, a.actor, e.epoch_seq,
	       a.applied_at, a.before_uop, a.after_uop, a.op, a.metadata
	FROM (
	    SELECT w.id,
	           count(*) FILTER (WHERE w.op = ANY(`+bumps+`)) OVER (
	               PARTITION BY w.bin_id ORDER BY w.id ROWS UNBOUNDED PRECEDING) AS epoch_seq
	    FROM bin_uop_audit w
	) e
	JOIN bin_uop_audit a ON a.id = e.id
	WHERE a.op IN ('stale_epoch_dropped', 'payload_mismatch_dropped')
	ORDER BY a.id`)); err != nil {
		return fmt.Errorf("v93 backfill drops: %w", err)
	}

	// Backfill part 3 — boundary ops, one row per epoch bump.
	if _, err := tx.Exec(ledgerSQL(tx, `INSERT INTO bin_uop_exception
		(kind, bin_id, payload_code, actor, epoch_seq, occurred_at, before_uop, after_uop, op, detail)
	SELECT 'boundary', a.bin_id, a.payload_code, a.actor,
	       count(*) FILTER (WHERE a.op = ANY(`+bumps+`)) OVER (
	           PARTITION BY a.bin_id ORDER BY a.id ROWS UNBOUNDED PRECEDING),
	       a.applied_at, a.before_uop, a.after_uop, a.op, a.detail
	FROM bin_uop_audit a
	WHERE a.op = ANY(`+bumps+`)
	ORDER BY a.id`)); err != nil {
		return fmt.Errorf("v93 backfill boundaries: %w", err)
	}
	return nil
}

// bumpOpsForBackfill is EpochBumpOps as it stood when v93 was written, spelled
// for the v93 backfill. It is spelled out rather than referenced because
// migrations.go cannot import store/audit (store/audit imports store-level
// helpers; the dependency direction would cycle). The audit-side set is pinned
// by TestEpochBumpOpsCoversEveryBumpSite, and THIS copy is pinned to that one by
// TestV93BackfillOpsMatchEpochBumpOps, so a new bump op arrives as two failing
// tests pointing at each other rather than as a silently short backfill.
//
// An op that STARTED bumping after v93 does not belong here: its rows written
// before that change did not bump, so they are not boundaries, and backfilling
// them as boundaries would invent history. sync_uop_and_claim is the one such
// op; the test names it.
// BumpOpsForBackfill exports the set for TestV93BackfillOpsMatchEpochBumpOps;
// see that test for why the pin exists.
var BumpOpsForBackfill = bumpOpsForBackfill

var bumpOpsForBackfill = []string{
	"set_for_production", "clear_and_claim", "clear_for_reuse",
	"released_empty", "released_partial", "released_empty_fallback",
	"released_partial_fallback", "released_capture_empty", "released_underpack",
	"edge_rollback",
}

// pgTextArraySQL renders a Go string slice as a QUOTED Postgres array literal
// ('{"a","b"}') for interpolation into a migration statement — the form
// `= ANY(...)` accepts directly. The migration path runs through tx.Exec; a
// literal (rather than a $n parameter) keeps the statement self-contained
// under pg_dump/replay, where parameter positions do not survive. Every
// element is a house op constant — no quoting hazards — but escape anyway so
// the helper is safe to reuse.
func pgTextArraySQL(xs []string) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = `"` + strings.ReplaceAll(x, `"`, `\"`) + `"`
	}
	return `'{` + strings.Join(parts, ",") + `}'`
}

// v92DropProductionLog retires the write-only production shadow. Every row since
// the §14 cutover (2026-06-15) is a strictly-lossier copy of a bin_uop_delta row
// in bin_uop_audit — verified diff = 0 on rows AND summed quantity for eight
// consecutive weeks at Springfield and every week at Hopkinsville. Its sole
// reader (ListProductionLog -> apiDemandLog) is gated on a demands row, and
// demands is empty at both plants; owner decision D1 records that it is not
// intended to be used.
//
// THE BASELINE'S COPY GOES WITH IT (postgres_ddl.go). schema.Apply runs the
// baseline on every startup ahead of this migration, so a CREATE left behind
// re-creates the table every boot, this migration's post-condition fails every
// boot, and the self-heal re-runs the drop every boot — the v24/v85 alarm
// documented at the v24 entry, which cannot be answered here by neutering a
// CREATE migration's verify because the creator is the baseline.
//
// ROLLBACK IS SELF-HEALING, unlike v91's. A Core binary from before this change
// still declares the table in ITS baseline, so rolling back re-creates it empty
// on first boot and the writer (deleted with this change) is gone anyway.
//
// IF EXISTS so a database seeded after this lands never had it.
func v92DropProductionLog(tx *sql.Tx) error {
	_, err := tx.Exec(`DROP TABLE IF EXISTS production_log`)
	return err
}

// v90MaintainedGroups installs the maintained-group config surface: the two
// node-keyed set tables, the third bin-type dimension, and mtimes on the two
// tables the group settings modal already writes.
//
// A MAINTAINED GROUP is a node group whose empty-carrier level Core holds — so
// many of this carrier type, unclaimed, at all times. Nothing reads any of this
// yet; the maintainer that will is a later phase. What lands here is the shape
// an operator edits.
//
// NOT "buffer", anywhere. bin_loaders.home_kind='buffer' already names a
// different thing with opposite semantics (a loader slot that counts as a
// window, budget-bearing, no fallback — targets.go), and the two would be read
// as one concept the first time somebody grepped for either.
//
// The two set tables mirror node_bin_types: composite PK, node FKs, no surrogate
// id. The scalars that go with them (maintain_enabled, strict_sourcing,
// maintenance_station, overflow_destination) were node_properties rows here; v169
// moved them into kanbans.
//
// length_in is the third dimension the schema never had: bin_types carries
// width_in and height_in, so a code like "45x58x32" holds its own length in the
// STRING and nowhere a query can reach. Metadata hygiene rather than behaviour —
// nothing fits carriers by geometry, and this does not start.
// v91DropBufferDest removes the retired loader staging group column.
//
// IF EXISTS so a database that never had it — or one this already ran on — is a
// no-op rather than an error; the runner records the version either way and the
// postcondition asks only that the column is gone.
func v91DropBufferDest(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE bin_loaders DROP COLUMN IF EXISTS buffer_dest`); err != nil {
		return fmt.Errorf("v91 drop bin_loaders.buffer_dest: %w", err)
	}
	return nil
}

func v90MaintainedGroups(tx *sql.Tx) error {
	stmts := []string{
		// One row per (group, carrier type) the group is to hold. want=0 is a
		// legitimate declared value ("none of this type") and is how a level is
		// zeroed without deleting the line; the row is deleted to stop declaring
		// the type at all. Same distinction bin_loader_quotas draws — and the two
		// tables stay separate on purpose: a quota is a PREFERENCE bounded by
		// never-2N, a maintained level is a CAP the resolver will enforce.
		`CREATE TABLE IF NOT EXISTS node_maintain_levels (
			group_node_id BIGINT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			bin_type_id   BIGINT NOT NULL REFERENCES bin_types(id) ON DELETE CASCADE,
			want          INTEGER NOT NULL CHECK (want >= 0),
			created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (group_node_id, bin_type_id)
		)`,
		// Which process NODES the group serves. The editor speaks "process"
		// because that is what a person points at; what is stored is the resolved
		// node set. When this was written claims were Edge-local and Core could
		// not read one; Core has since mirrored the style claims
		// (store/plantclaims, the plant.claims feed), but the group still
		// stores the nodes it serves, not the claims that name them.
		`CREATE TABLE IF NOT EXISTS node_maintain_supports (
			group_node_id   BIGINT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			process_node_id BIGINT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (group_node_id, process_node_id)
		)`,
		// The third dimension. Declared in the baseline CREATE TABLE too, so a
		// fresh database gets it there and an aged one gets it here — the ordinary
		// two-place pattern. It is NOT in migrateAddBaselineColumns: that list is
		// for columns the baseline ASSUMES PRESENT (an index inside schema.Apply
		// that would fail ahead of this migration), and nothing indexes length_in.
		`ALTER TABLE bin_types ADD COLUMN IF NOT EXISTS length_in DOUBLE PRECISION NOT NULL DEFAULT 0`,
		// mtimes on the modal's own two tables. node_properties had created_at and
		// nothing else, so an UPSERT that changed a value left the row looking
		// untouched; node_bin_types had no timestamps at all. The audit rows say
		// who and what — SPR Finding 3 was that the ROWS could not corroborate it
		// ("cannot be proven with the current schema"). Additive, no reader
		// changes: the columns exist to be read off a plant later.
		`ALTER TABLE node_properties ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`,
		`ALTER TABLE node_bin_types ADD COLUMN IF NOT EXISTS created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v90 maintained groups: %w", err)
		}
	}
	return nil
}

// v99PayloadManifestPartsPerCycle renames payload_manifest.quantity to
// parts_per_cycle. A RENAME ONLY — the value is already the ratio.
//
// THIS ALMOST DIVIDED BY uop_capacity, AND THAT WOULD HAVE BEEN WRONG. The
// argument for dividing was read off the code: resolveTemplateManifest copies
// `quantity` verbatim into a bin manifest in the same call that writes
// uop_remaining = payload.uop_capacity, which implies the two describe the same
// full bin and so that `quantity` is a full-bin nominal. It does not. The two
// fields disagreed because the manifest's copy was meaningless, which is the
// nominal-vs-actual defect this project deletes it over — not because
// `quantity` held a count.
//
// MEASURED at both plants on 2026-09-05, before this migration ran anywhere:
//
//	Springfield  127 rows: 122 at quantity=1, 4 at 0, 1 at 2.
//	                       uop_capacity 100..18000.
//	                       ZERO rows where quantity = uop_capacity.
//	Hopkinsville  17 rows:  16 at quantity=1, 1 at 24 (a Test-Payload fixture,
//	                       the only row anywhere with quantity = uop_capacity).
//
// A full-bin nominal for a 4500-cycle payload would read 4500. Every one of
// them reads 1. The column has always been the ratio; nobody ever populated it
// as a count. Dividing would have flattened the one genuine 2-per-cycle
// template to 1 and turned four deliberate zeroes into ones — inventing parts
// in an inventory ledger, which is the failure this whole project exists to
// avoid.
//
// The DEFAULT moves 0 -> 1 because that is what the data says the ordinary case
// is, and because a new template line defaulting to zero contributes nothing to
// any count while looking configured.
func v99PayloadManifestPartsPerCycle(tx *sql.Tx) error {
	// Idempotent by inspection: PostgreSQL has no
	// ALTER TABLE ... RENAME COLUMN IF EXISTS.
	if !schema.ColumnExists(tx, "payload_manifest", "quantity") {
		return nil
	}
	if _, err := tx.Exec(`ALTER TABLE payload_manifest RENAME COLUMN quantity TO parts_per_cycle`); err != nil {
		return fmt.Errorf("v99 rename payload_manifest.quantity: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE payload_manifest ALTER COLUMN parts_per_cycle SET DEFAULT 1`); err != nil {
		return fmt.Errorf("v99 set parts_per_cycle default: %w", err)
	}

	// Flag the rows that are NOT one-per-cycle. That is the whole review list,
	// and it is short by measurement: five rows at Springfield, one at
	// Hopkinsville. The predicate is "<> 1" rather than anything involving
	// uop_capacity because the ratio and the capacity are independent numbers —
	// comparing them was the mistake above, written down as a query.
	//
	// A zero is called out separately: it means the part is counted as absent
	// from every bin of that payload, which is a legitimate thing to declare
	// and an easy thing to have left behind by accident.
	rows, err := tx.Query(`
		SELECT p.code, pm.part_number, pm.parts_per_cycle, p.uop_capacity
		  FROM payload_manifest pm
		  JOIN payloads p ON p.id = pm.payload_id
		 WHERE pm.parts_per_cycle <> 1
		 ORDER BY p.code, pm.part_number`)
	if err != nil {
		return fmt.Errorf("v99 survey payload_manifest ratios: %w", err)
	}
	var flagged int
	for rows.Next() {
		var code, part string
		var perCycle, capacity int64
		if err := rows.Scan(&code, &part, &perCycle, &capacity); err != nil {
			rows.Close()
			return fmt.Errorf("v99 scan survey row: %w", err)
		}
		flagged++
		if perCycle == 0 {
			log.Printf("migrations: v99 payload %s part %s: parts_per_cycle is 0 — this part will "+
				"be counted as absent from every bin of this payload; have SCO confirm that is meant",
				code, part)
			continue
		}
		log.Printf("migrations: v99 payload %s part %s: parts_per_cycle %d (a full %d-cycle bin "+
			"therefore holds %d) — not one-per-cycle; have SCO confirm the ratio",
			code, part, perCycle, capacity, perCycle*capacity)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("v99 survey payload_manifest ratios: %w", err)
	}
	rows.Close()
	if flagged > 0 {
		log.Printf("migrations: v99 flagged %d payload_manifest row(s) for SCO review", flagged)
	}
	return nil
}

// v100DropLogCMSTransactionsProperty removes the retired boundary property.
//
// Defensive rather than corrective: nothing wrote log_cms_transactions in
// production, which is precisely why the predicate that read it was dangerous —
// its DEFAULT was its whole behaviour. The rows this deletes should not exist;
// deleting them means a plant that somehow has one cannot have the old key
// silently outlive the code that understood it.
//
// cms_storeroom, which replaces it, is inserted per plant at cutover. There is
// nothing to migrate ACROSS: the old key was a boolean about whether to log,
// the new one is a storeroom code, and no value of the first implies a value of
// the second.
func v100DropLogCMSTransactionsProperty(tx *sql.Tx) error {
	res, err := tx.Exec(`DELETE FROM node_properties WHERE key = 'log_cms_transactions'`)
	if err != nil {
		return fmt.Errorf("v100 drop log_cms_transactions properties: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("migrations: v100 removed %d log_cms_transactions node propert(ies) — "+
			"CMS boundaries are now declared by cms_storeroom and must be re-declared", n)
	}
	return nil
}

// v101DropCMSTransactionDerivedColumns removes three columns that stored a
// derived value beside the value it was derived from.
//
//   - txn_type was sign(delta) as a word. Two columns for one fact, free to
//     disagree, and the pair is only ever read as one of them.
//   - qty_before / qty_after were computed at INSERT time from a recursive
//     scan of every bin under the boundary. That is not sound under concurrent
//     moves — two bins crossing at once each read a total the other was about
//     to change — and their only reader was three columns of a diagnostics
//     table. delta says what happened; a running total is a query, not a
//     column.
//
// THIS IS THE ONE IRREVERSIBLE STEP IN THE PROJECT. The historical values are
// gone. pg_dump cms_transactions at both plants before this runs.
//
// It also drops source_type's DEFAULT 'movement'. Every writer sets it
// explicitly, so the default documents an assumption nothing relies on — and
// after the correction path was removed there is exactly one legal value for
// new rows, which makes a default that silently supplies it a place for a
// future writer to forget. The COLUMN stays: historical rows carry
// source_type='correction' and remain browsable.
func v101DropCMSTransactionDerivedColumns(tx *sql.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE cms_transactions
		DROP COLUMN IF EXISTS qty_before,
		DROP COLUMN IF EXISTS qty_after,
		DROP COLUMN IF EXISTS txn_type`); err != nil {
		return fmt.Errorf("v101 drop cms_transactions derived columns: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE cms_transactions ALTER COLUMN source_type DROP DEFAULT`); err != nil {
		return fmt.Errorf("v101 drop cms_transactions.source_type default: %w", err)
	}
	return nil
}

// v102CMSPostings adds the middleware POST lifecycle and the three columns that
// link a transaction to the POST that carried it.
//
// NO FOREIGN KEYS, deliberately. cms_transactions.node_id's FK-without-ON-DELETE
// already broke a bulk carrier-node retire, and bin_uop_ledger.loader_id is a
// plain value for the same reason. A posting outliving a deleted transaction is
// a stale row; a posting that BLOCKS a delete is an outage.
//
// The pending index is partial on status='pending' and that is load-bearing
// rather than an optimisation. The poster must never pick up an inflight row —
// a row is inflight because a POST for it may already have landed, and
// re-POSTing it is how you double-book an inventory transfer with no
// idempotency key to save you. An index that cannot answer for inflight rows is
// a second place the rule is written down.
func v102CMSPostings(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS cms_postings (
			id                 BIGSERIAL PRIMARY KEY,
			-- batch_key is one uuid per POST array; body_sha is the sha256 of
			-- the canonical JSON we sent. Both are written BEFORE the POST, so
			-- a crash mid-flight leaves a row that says exactly what was sent.
			batch_key          TEXT        NOT NULL,
			body_sha           TEXT        NOT NULL,
			-- pending | inflight | posted | rejected | failed
			status             TEXT        NOT NULL DEFAULT 'pending',
			transaction_id     TEXT        NOT NULL DEFAULT '',
			http_status        INT,
			attempts           INT         NOT NULL DEFAULT 0,
			-- requeue_count is separate from attempts on purpose: the
			-- reconciler flipping an inflight row back to pending is a
			-- different event from a send failing, and a loop between the two
			-- has to be boundable without also shortening the retry budget.
			requeue_count      INT         NOT NULL DEFAULT 0,
			next_retry_at      TIMESTAMPTZ,
			last_error         TEXT        NOT NULL DEFAULT '',
			created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			inflight_at        TIMESTAMPTZ,
			posted_at          TIMESTAMPTZ,
			settled_at         TIMESTAMPTZ
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cms_postings_pending ON cms_postings(next_retry_at)
			WHERE status = 'pending'`,
		`CREATE INDEX IF NOT EXISTS idx_cms_postings_inflight ON cms_postings(id)
			WHERE status = 'inflight'`,
		`CREATE INDEX IF NOT EXISTS idx_cms_postings_txid ON cms_postings(transaction_id)
			WHERE transaction_id <> ''`,

		// posting_id is NULL until a posting claims the row — that is what
		// "not yet sent" means, and the partial index below is the queue.
		`ALTER TABLE cms_transactions ADD COLUMN IF NOT EXISTS posting_id BIGINT`,
		// AND THE ROWS THAT PREDATE THE FEED ARE NOT IN THAT QUEUE. Adding the
		// column makes it NULL for every historical row — 1109 at Springfield,
		// 355 at Hopkinsville, measured 2026-09-05 — and NULL is the health
		// surface's definition of "recorded but never queued for posting",
		// which outranks most real findings in the verdict. Left unbackfilled,
		// Hopkinsville's card would read "355 transactions have been recorded
		// but never queued" on day one, permanently, hiding everything beneath
		// it: a health page that cannot go green stops being read, which costs
		// more than the silence it was built to prevent.
		//
		// 0 is a sentinel meaning "predates the CMS integration". It is safe
		// as a value because there are no foreign keys here (see above) and no
		// posting has id 0 — BIGSERIAL starts at 1 — so nothing can mistake
		// one of these rows for a posting's member. It is also the watermark:
		// max(id) where posting_id = 0 is the boundary above which every
		// unclaimed row is genuinely new work.
		`UPDATE cms_transactions SET posting_id = 0 WHERE posting_id IS NULL`,
		// robot_id and storeroom are captured at build time. robot_id is the
		// AMR that carried the bin; storeroom is the CMS code of the boundary
		// this row is about, so the wire layer needs no reach-back to the node
		// tree to answer "which storeroom".
		`ALTER TABLE cms_transactions ADD COLUMN IF NOT EXISTS robot_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE cms_transactions ADD COLUMN IF NOT EXISTS storeroom TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_cms_txn_unposted ON cms_transactions(id)
			WHERE posting_id IS NULL`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("v102 cms postings: %w", err)
		}
	}
	return nil
}
