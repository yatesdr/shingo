package main

import (
	"os"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestSoakstat_NeverMigratesTheCoreItMeasures holds soakstat to a read-only
// open, since store.Open migrates.
//
// Scar: a soakstat built newer than the Core under test rewrote that Core's
// schema mid-run.
func TestSoakstat_NeverMigratesTheCoreItMeasures(t *testing.T) {
	src, err := os.ReadFile("main.go")
	testutil.MustNoErr(t, err, "")
	if strings.Contains(string(src), "store.Open(") {
		t.Fatal("soakstat opens Core's database with store.Open, which migrates it; use store.OpenWithoutMigrate")
	}
	if !strings.Contains(string(src), "store.OpenWithoutMigrate(") {
		t.Fatal("soakstat no longer opens Core's database read-only; re-derive this guard")
	}
}
