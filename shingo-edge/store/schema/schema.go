// Package schema holds the Edge's schema: the generated baseline a new file is
// born on (baseline.sql), and the reader of a schema's shape (shape.go).
//
// The baseline is the one home of the shape, and a numbered migration above
// it (store/migrations.go) the one way to change it. Columns takes a *sql.DB,
// not the outer *store.DB: store imports this package, which should import
// nothing of store's.
package schema

import "database/sql"

// Column is one column of a table as pragma_table_info reports it: the name and
// the DECLARED type, in ordinal order.
type Column struct{ Name, Type string }

// Columns returns every column of the named table, in ordinal order; a table
// that does not exist answers an empty list, not an error. It lets one table
// mirror another without either column list written twice: the loader-claim
// quarantine (store.DB.QuarantineLoaderClaims) moves a claim's every column by
// these names into style_node_claims_quarantine, where a hand-kept copy of the
// list would drift at the next added column.
func Columns(db *sql.DB, tableName string) ([]Column, error) {
	rows, err := db.Query(`SELECT name, COALESCE(type, '') FROM pragma_table_info('` + tableName + `') ORDER BY cid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Column
	for rows.Next() {
		var c Column
		if err := rows.Scan(&c.Name, &c.Type); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
