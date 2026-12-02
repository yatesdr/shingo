package plan

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// read_vs_missing.go: "that node does not exist" and "the database did not
// answer" are different facts. The store's node getters return sql.ErrNoRows
// for absent and anything else for a failed read (store/nodes ScanNode), and
// the two are disposed of differently:
//
//   - READ FAILED → park, under a cause of its own and not lane-busy: an outage
//     parks dozens of orders at once, and congestion would send an operator to
//     the lanes. Every such site is scanner-reachable, so the ordinary retry
//     re-drives it.
//   - GENUINELY ABSENT → terminal, with a message that says what to fix
//     (ConfigFailure): no retry invents a lane that is not there.

// ReadFailed reports whether an error from a node/row lookup is a FAILED READ
// rather than a genuine absence.
//
// A nil error is not a failure. sql.ErrNoRows is not a failure either — it is the
// answer "there is nothing there", which is exactly the terminal case.
func ReadFailed(err error) bool {
	return err != nil && !errors.Is(err, sql.ErrNoRows)
}

// ConfigFailure renders the operator-facing message for something Core was told
// to use and cannot find.
//
// The wording is deliberate and uniform across the sites that use it. "config
// failure" says whose problem it is, the KIND says what sort of thing is
// missing, and the IDENTIFIER says which one — because the first question anyone
// asks is "which lane?" and an error that cannot answer it sends them reading
// logs instead of fixing the configuration.
func ConfigFailure(kind, identifier string) string {
	return configFailurePrefix + fmt.Sprintf("%s %s does not exist", kind, identifier)
}

// configFailurePrefix is the opening of every message ConfigFailure renders,
// and the ONE thing IsConfigFailure matches on.
const configFailurePrefix = "config failure: "

// IsConfigFailure reports whether a terminal detail was written by
// ConfigFailure, i.e. whether the thing that stopped is a human's to fix. It
// reads a sentence for a machine fact, which holds here because the fact does
// not live only in prose: the prefix is a constant, ConfigFailure its one
// writer and this its one reader, so rewording the message cannot break the
// match (an error_code column on orders would be the migration-sized answer).
// The compound parent reads it: a demand survives its dig's failure, which is
// congestion, but not a leg that failed on a node that is not there, which
// fails loudly so the engineer can fix it.
func IsConfigFailure(detail string) bool {
	return strings.HasPrefix(detail, configFailurePrefix)
}

// ConfigFailureID is ConfigFailure for the sites that hold an id rather than a
// name — a lane resolved from a bin's node_id, say. An id is still findable; a
// blank is not.
func ConfigFailureID(kind string, id int64) string {
	return ConfigFailure(kind, fmt.Sprintf("id %d", id))
}
