package store

import (
	"database/sql"
	"fmt"
	"strings"

	"shingocore/store/schema"
)

// v211 drops what the station log left with no reader: cell_part_events, the
// old stream's tick projection, with its monthly partitions (the cells pages
// read Core's copy of each station's log); bin_uop_delta_daily, the daily
// roll-up of the delta applier's ledger rows; and edge_registry's tick lag
// columns (tick_pending, tick_oldest_unsent_age_ms, tick_reported_at,
// tick_rejected). Nothing writes or reads any of them. Down recreates each,
// empty, in the baseline's shape with v185's comments. One transaction.
// Idempotent (IF EXISTS).
// PIN: TestV211_UpAndDown

// v211TickColumns are edge_registry's tick columns, each with its type as the
// baseline declared it.
var v211TickColumns = [][2]string{{"tick_pending", "bigint"}, {"tick_oldest_unsent_age_ms", "bigint"},
	{"tick_reported_at", "timestamp with time zone"}, {"tick_rejected", "bigint DEFAULT 0 NOT NULL"}}

// v211Restore is the two tables as the v210 baseline declared them: their
// keys, sequence and indexes. A partition of cell_part_events is the release
// before v211's to make, at its boot, as it did.
var v211Restore = []string{
	`CREATE TABLE public.cell_part_events (
		id bigint NOT NULL,
		station_uid text NOT NULL,
		recorded_at timestamp with time zone NOT NULL,
		edge_snapshot_id bigint NOT NULL,
		count_value bigint DEFAULT 0 NOT NULL,
		delta bigint DEFAULT 0 NOT NULL,
		anomaly text DEFAULT ''::text NOT NULL,
		process_id bigint DEFAULT 0 NOT NULL,
		style_id bigint DEFAULT 0 NOT NULL)
	PARTITION BY RANGE (recorded_at)`,
	`CREATE SEQUENCE public.cell_part_events_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1`,
	`ALTER SEQUENCE public.cell_part_events_id_seq OWNED BY public.cell_part_events.id`,
	`ALTER TABLE ONLY public.cell_part_events ALTER COLUMN id SET DEFAULT nextval('public.cell_part_events_id_seq'::regclass)`,
	`CREATE INDEX idx_cell_part_events_station_uid_time ON public.cell_part_events USING btree (station_uid, recorded_at)`,
	`CREATE UNIQUE INDEX uq_cell_part_events_tick ON public.cell_part_events USING btree (station_uid, edge_snapshot_id, recorded_at)`,
	`CREATE TABLE public.bin_uop_delta_daily (
		day date NOT NULL,
		bin_id bigint NOT NULL,
		epoch_seq bigint NOT NULL,
		payload_code text DEFAULT ''::text NOT NULL,
		reason text DEFAULT ''::text NOT NULL,
		station_uid text DEFAULT ''::text NOT NULL,
		ticks integer NOT NULL,
		consumed integer NOT NULL,
		added integer NOT NULL,
		first_uop integer,
		last_uop integer,
		min_uop integer,
		crossings integer DEFAULT 0 NOT NULL)`,
	`ALTER TABLE ONLY public.bin_uop_delta_daily ADD CONSTRAINT bin_uop_delta_daily_pkey
		PRIMARY KEY (day, bin_id, epoch_seq, payload_code, reason, station_uid)`,
}

// v211Up is migration 211's apply function.
func v211Up(tx *sql.Tx) error {
	for _, t := range []string{"cell_part_events", "bin_uop_delta_daily"} {
		if schema.TableExists(tx, t) {
			if err := migrationExec(tx, "v211 lock", `LOCK TABLE `+t+` IN ACCESS EXCLUSIVE MODE`); err != nil {
				return err
			}
		}
	}
	var drop strings.Builder
	drop.WriteString(`ALTER TABLE edge_registry`)
	for i, c := range v211TickColumns {
		if i > 0 {
			drop.WriteString(",")
		}
		drop.WriteString(` DROP COLUMN IF EXISTS ` + c[0])
	}
	for _, q := range []string{`DROP TABLE IF EXISTS cell_part_events`, `DROP TABLE IF EXISTS bin_uop_delta_daily`, drop.String()} {
		if err := migrationExec(tx, "v211", q); err != nil {
			return err
		}
	}
	return nil
}

// v211Verify is v211's post-condition: both tables and the four columns are
// gone. Catalog reads only.
func v211Verify(q schema.Querier) bool {
	for _, c := range v211TickColumns {
		if !schema.ColumnAbsent(q, "edge_registry", c[0]) {
			return false
		}
	}
	return schema.TableAbsent(q, "cell_part_events") && schema.TableAbsent(q, "bin_uop_delta_daily")
}

// v211Down recreates both tables, empty, and the four columns, the counts at
// their defaults.
func v211Down(tx *sql.Tx) error {
	var comments []string
	for _, prefix := range []string{"COMMENT ON TABLE cell_part_events IS ", "COMMENT ON TABLE bin_uop_delta_daily IS "} {
		c, err := v185Comment(prefix)
		if err != nil {
			return fmt.Errorf("v211 down: %w", err)
		}
		comments = append(comments, c)
	}
	var add strings.Builder
	add.WriteString(`ALTER TABLE edge_registry`)
	for i, c := range v211TickColumns {
		if i > 0 {
			add.WriteString(",")
		}
		add.WriteString(` ADD COLUMN IF NOT EXISTS ` + c[0] + ` ` + c[1])
	}
	qs := []string{add.String()}
	if !schema.TableExists(tx, "cell_part_events") {
		qs = append(qs, v211Restore...)
		qs = append(qs, comments...)
	}
	for _, q := range qs {
		if err := migrationExec(tx, "v211 down", q); err != nil {
			return err
		}
	}
	return nil
}
