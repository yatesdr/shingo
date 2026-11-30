// Package helpers holds low-level utilities shared by the Edge store's
// sub-packages, under store/internal so Go's internal rule bounds it to
// shingoedge/store/.... It mirrors shingocore/store/internal/helpers; the Edge
// adds ScanTime and ScanTimePtr because its SQLite schema stores timestamps as
// text, and TimeLayout so a computed cutoff is formatted as the schema stores
// it.
package helpers

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// TimeLayout is the canonical SQLite timestamp format used by edge.
const TimeLayout = "2006-01-02 15:04:05"

// RowScanner is implemented by *sql.Rows and allows scan helper
// functions to iterate over query results generically without
// requiring callers to import database/sql just for the interface.
type RowScanner interface {
	Next() bool
	Scan(...any) error
	Err() error
}

// ScanTime parses a SQLite-formatted UTC timestamp, and returns the zero time
// on a parse error: scan helpers do not fail on a bad timestamp string, the
// caller handles the zero time. It accepts RFC3339 too: several columns are
// written as RFC3339Nano (demand_origins_open.opened_at, supply_refusals,
// style_node_claims.below_reorder_since), and one read through a generic scan
// helper would otherwise come back unset while the database holds it.
// PIN: TestScanTimeAcceptsBothLayouts
func ScanTime(s string) time.Time {
	if t, err := time.ParseInLocation(TimeLayout, s, time.UTC); err == nil {
		return t
	}
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t.UTC()
}

// ScanTimePtr parses an optional timestamp from a sql.NullString.
// Returns nil for a NULL or un-parseable timestamp. Accepts both layouts,
// for the reason on ScanTime.
func ScanTimePtr(ns sql.NullString) *time.Time {
	if !ns.Valid {
		return nil
	}
	if t, err := time.ParseInLocation(TimeLayout, ns.String, time.UTC); err == nil {
		return &t
	}
	t, err := time.Parse(time.RFC3339Nano, ns.String)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}

// SlugName converts a human name to a URL/code-safe slug. If the
// result is empty the fallback string is returned instead.
func SlugName(name, fallback string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" {
		return fallback
	}
	var b strings.Builder
	prevDash := false
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return fallback
	}
	return out
}

// GenerateUniqueCode finds a unique code within a scoped table. It
// tries `base` first, then `base-2`, `base-3`, etc. up to `base-9999`.
// table is the SQL table name, scopeCol is the column used to scope
// uniqueness (e.g. "process_id"), and scopeID is the value for that
// column. Takes an *sql.DB directly (not *store.DB) so this helper is
// reachable from every sub-package without creating an import cycle
// through the outer store/ package.
func GenerateUniqueCode(db *sql.DB, table, scopeCol string, scopeID int64, base, fallback string) (string, error) {
	if base == "" {
		base = fallback
	}
	query := fmt.Sprintf(`SELECT 1 FROM %s WHERE %s=? AND code=? LIMIT 1`, table, scopeCol)
	for i := 1; i <= 9999; i++ {
		candidate := base
		if i > 1 {
			candidate = fmt.Sprintf("%s-%d", base, i)
		}
		var exists int
		err := db.QueryRow(query, scopeID, candidate).Scan(&exists)
		if err == sql.ErrNoRows {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("could not generate unique code in %s", table)
}
