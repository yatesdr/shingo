package store

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain opens and closes one throwaway database on the main goroutine
// before any parallel test starts, so the library's one-time global
// initialisation (_sqlite3MutexInit in modernc.org/sqlite/lib/sqlite_linux_amd64.go)
// runs once, on one goroutine: two parallel first Opens race on its unlocked
// statics under -race. The race is the library's, not this package's.
//
// After the tests it deletes the template directory coverageDB builds once per
// binary, which nothing else removes. It returns rather than calling os.Exit,
// so that cleanup runs; the binary still exits with m.Run's code.
func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "shingoedge-store-warmup-*")
	if err == nil {
		dbPath := filepath.Join(tmpDir, "warmup.db")
		if db, openErr := Open(dbPath); openErr == nil {
			_ = db.Close()
		}
		_ = os.RemoveAll(tmpDir)
	}
	m.Run()
	if coverageTplPath != "" {
		_ = os.RemoveAll(filepath.Dir(coverageTplPath))
	}
}
