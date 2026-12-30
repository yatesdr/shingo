//go:build docker

package testdb

import (
	"strings"
	"testing"

	"shingocore/store"
)

// OpenCounted is a test database whose statements are counted, and can be failed
// (FailNth).
func OpenCounted(t testing.TB) (*store.DB, *store.QueryCounter) {
	t.Helper()
	_, cfg := OpenWithConfig(t)
	db, counter, err := store.OpenCounting(cfg)
	if err != nil {
		t.Fatalf("open the counting store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db, counter
}

// FailNth runs ask while the nth statement it makes fails, and answers that
// statement on one line, "" where ask made fewer. database/sql asks again at once
// for one that is in no transaction, and that fails too. A rollback is not
// counted: it cannot be what goes wrong first.
func FailNth(counter *store.QueryCounter, n int, ask func()) string {
	asked, failed, again := 0, "", false
	counter.FailWhen(func(sql string) bool {
		if strings.EqualFold(sql, "rollback") {
			return false
		}
		if again = again && sql == failed; again {
			return true
		}
		if asked++; asked == n {
			failed, again = sql, true
		}
		return again
	})
	defer counter.FailWhen(nil)
	ask()
	return strings.Join(strings.Fields(failed), " ")
}
