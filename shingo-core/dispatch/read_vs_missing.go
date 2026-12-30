package dispatch

import "shingocore/dispatch/plan"

// read_vs_missing.go — "that node does not exist" and "the database did not
// answer" are different facts. The distinction, and the one renderer and reader
// of the operator's "config failure" message, live in the planner
// (plan/read_vs_missing.go). readFailed, databaseFault and notRead are its names
// for the dispatch sites where a local plan variable shadows the package.

// readFailed reports whether an error from a node/row lookup is a FAILED READ
// rather than a genuine absence. See plan.ReadFailed.
func readFailed(err error) bool { return plan.ReadFailed(err) }

// databaseFault reports whether err is the database not answering, asked of an error
// that may as well be a refusal of Core's own. See plan.DatabaseFault.
func databaseFault(err error) bool { return plan.DatabaseFault(err) }

// notRead is err, the failure of one read of what, as databaseFault reads it. See
// plan.NotRead.
func notRead(what string, err error) error { return plan.NotRead(what, err) }

// ifUnread is notRead for a look-up that failed, and nil for one that found the row
// or found that there is none.
func ifUnread(what string, err error) error {
	if !readFailed(err) {
		return nil
	}
	return notRead(what, err)
}
