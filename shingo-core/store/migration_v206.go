package store

import (
	"database/sql"

	"shingocore/store/schema"
)

// v206 adds read indexes (v206Indexes), drops the ledger's prefix index
// (v206Prefix), and keys the corrections on the unsent rows (v206Key), so a
// sent correction's successor at its row is a row of its own
// (helpers.WriteCorrectionTx). Down drops the indexes and puts back the
// prefix index and v203's key, keeping the newest of the corrections that
// share one. One transaction.
// PIN: TestV206_UpAndDown

// v206Indexes are the four indexes, each name with its table and columns.
// idx_station_log_verdicts_node bounds the no-cart read to a seat's node's
// verdicts after its last cart word (stationlog.NoCartSince);
// idx_bin_uop_ledger_bin_time_id and idx_station_log_verdicts_cart_time page
// the per-bin timeline (stationlog.CartPageSQL); idx_station_log_core_link
// holds each station's Core link rows, so its newest is read without walking
// the rows after it (stationlog.NotHearingCore).
var v206Indexes = []struct{ name, def string }{
	{"idx_station_log_verdicts_node", `station_log_verdicts (station_uid, kind, node, era, id)`},
	{"idx_bin_uop_ledger_bin_time_id", `bin_uop_ledger (bin_id, applied_at DESC, id DESC)`},
	{"idx_station_log_verdicts_cart_time",
		`station_log_verdicts (cart, decided_at DESC, era DESC, id DESC) WHERE cart IS NOT NULL`},
	{"idx_station_log_core_link",
		`station_log (station_uid, era, id) WHERE kind IN ('core_heard', 'core_not_heard')`},
}

// v206Prefix is the ledger's index on (bin_id, applied_at DESC), the prefix
// of idx_bin_uop_ledger_bin_time_id: Up drops it, Down puts it back.
var v206Prefix = struct{ name, def string }{"idx_bin_uop_ledger_bin_time", `bin_uop_ledger (bin_id, applied_at DESC)`}

// v206Key is the corrections' key from v206: a unique index on v203's
// columns over the unsent rows. v203Key is the constraint it replaces, on
// v203KeyColumns.
const (
	v206Key        = `station_log_corrections_unsent_once`
	v203Key        = `station_log_corrections_once`
	v203KeyColumns = `station_uid, kind, node, cart, as_of_era, as_of`
)

// v206Up is migration 206's apply function.
func v206Up(tx *sql.Tx) error {
	steps := []string{`SET LOCAL statement_timeout = 0`}
	for _, ix := range v206Indexes {
		steps = append(steps, `CREATE INDEX IF NOT EXISTS `+ix.name+` ON `+ix.def)
	}
	steps = append(steps, `DROP INDEX IF EXISTS `+v206Prefix.name,
		`CREATE UNIQUE INDEX IF NOT EXISTS `+v206Key+` ON station_log_corrections (`+v203KeyColumns+
			`) WHERE sent_at IS NULL`,
		`ALTER TABLE station_log_corrections DROP CONSTRAINT IF EXISTS `+v203Key)
	for _, q := range steps {
		if err := migrationExec(tx, "v206", q); err != nil {
			return err
		}
	}
	return nil
}

// v206Verify is v206's post-condition: the four indexes and v206's key are
// there, and the prefix index and v203's key (the index its constraint owns)
// are not. Catalog reads only.
func v206Verify(q schema.Querier) bool {
	there := schema.IndexExists(q, v206Key) && schema.IndexAbsent(q, v203Key) &&
		schema.IndexAbsent(q, v206Prefix.name)
	for _, ix := range v206Indexes {
		there = there && schema.IndexExists(q, ix.name)
	}
	return there
}

// v206Down drops the four indexes, puts back the prefix index, and puts
// back v203's key: of the corrections that share it (a sent one and its
// successors), the newest stays. Like v206Up it lifts the statement timeout:
// the prefix index is built over the whole ledger.
func v206Down(tx *sql.Tx) error {
	steps := []string{`SET LOCAL statement_timeout = 0`}
	for _, ix := range v206Indexes {
		steps = append(steps, `DROP INDEX IF EXISTS `+ix.name)
	}
	steps = append(steps, `CREATE INDEX IF NOT EXISTS `+v206Prefix.name+` ON `+v206Prefix.def,
		`DROP INDEX IF EXISTS `+v206Key,
		`DELETE FROM station_log_corrections d USING station_log_corrections n
			WHERE n.station_uid = d.station_uid AND n.kind = d.kind AND n.node = d.node AND n.cart = d.cart
			  AND n.as_of_era = d.as_of_era AND n.as_of = d.as_of AND n.id > d.id`,
		`ALTER TABLE station_log_corrections DROP CONSTRAINT IF EXISTS `+v203Key,
		`ALTER TABLE station_log_corrections ADD CONSTRAINT `+v203Key+` UNIQUE (`+v203KeyColumns+`)`)
	for _, q := range steps {
		if err := migrationExec(tx, "v206 down", q); err != nil {
			return err
		}
	}
	return nil
}
