//go:build docker

package store_test

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// compound_sealed_docker_test.go — orders.open_for_children, the explicit
// sealedness of a compound parent.
//
// Sealed is !open. Two readers infer "this reshuffle is finished" from "all its
// children are terminal", and that inference holds only while every child
// exists up front. This column is what will carry the difference once it does
// not.

// TestCompoundSealed_BornSealed pins that an order is born sealed without
// anybody saying so: the column defaults to false with no backfill, correct only
// if false is the true reading for a row nobody spoke for. Create does not bind
// the column, so this takes the path existing rows took.
//
// MUTATION (verified): change the DDL and migration default to `DEFAULT true`.
// This fires ("a freshly created order reads OPEN"), and it is the only test
// that would: the sweep and the success arm treat open as "do nothing", so a
// wrong default quietly stops reshuffles finishing.
func TestCompoundSealed_BornSealed(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	o := testdb.CreateOrder(t, db)

	got, err := db.GetOrder(o.ID)
	if err != nil {
		t.Fatalf("reload order: %v", err)
	}
	if got.OpenForChildren {
		t.Fatal("a freshly created order reads OPEN for children. Every compound writes all of its " +
			"children in one transaction and never adds more, so sealed is the true reading for every " +
			"row that predates this column — and the migration states that by defaulting to false " +
			"rather than backfilling. An open default would strand every in-flight reshuffle at deploy")
	}
}

// TestCompoundSealed_OneWriterBothWays: the writer sets the fact and the reader
// reads it back, in both directions, through the production call.
//
// Both directions, so a writer that worked only one way fails.
//
// MUTATION (verified): drop `open_for_children` from SelectCols and scan a
// constant instead. The re-read arms fire; the column round-trips through one
// scan path (ScanOrders delegates to ScanOrder).
func TestCompoundSealed_OneWriterBothWays(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent := testdb.CreateOrder(t, db)

	if err := db.SetCompoundOpen(parent.ID, true); err != nil {
		t.Fatalf("open compound: %v", err)
	}
	gotRaw, err := db.GetOrder(parent.ID)
	if got := testutil.Must(t, gotRaw, err, "db.GetOrder(parent.ID)"); !got.OpenForChildren {
		t.Fatal("parent did not read back OPEN after SetCompoundOpen(true)")
	}

	if err := db.SetCompoundOpen(parent.ID, false); err != nil {
		t.Fatalf("seal compound: %v", err)
	}
	gotRaw, err = db.GetOrder(parent.ID)
	if got := testutil.Must(t, gotRaw, err, "db.GetOrder(parent.ID)"); got.OpenForChildren {
		t.Fatal("parent did not read back SEALED after SetCompoundOpen(false) — a reshuffle that " +
			"cannot be sealed never completes")
	}
}

// TestCompoundSealed_MissingOrderIsAnError: a seal aimed at a row that is not
// there is reported, not dropped.
//
// An UPDATE whose zero-row result nobody reads would let a caller believe it
// sealed a parent it did not, found later as a reshuffle that completed half
// dug.
//
// MUTATION (verified): drop the RowsAffected check and return nil. This test's
// "expected an error" assertion fires; the two tests above stay green.
func TestCompoundSealed_MissingOrderIsAnError(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	if err := db.SetCompoundOpen(9_000_000_001, true); err == nil {
		t.Fatal("SetCompoundOpen against a nonexistent order returned nil — the caller believes it " +
			"wrote a fact that no row carries")
	}
}
