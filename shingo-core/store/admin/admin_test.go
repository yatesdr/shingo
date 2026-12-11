//go:build docker

package admin_test

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/admin"
)

func TestCoverage_AdminUserExists_Empty(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	exists, err := admin.AnyExists(db.DB)
	testutil.MustNoErr(t, err, "AnyExists empty")
	if exists {
		t.Error("AnyExists on empty table should be false")
	}
}

func TestCoverage_CreateAdminUserAndGet(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testutil.MustNoErr(t, admin.Create(db.DB, "alice", "hash-alice"), "Create")
	got, err := admin.Get(db.DB, "alice")
	testutil.MustNoErr(t, err, "Get hit")
	if got.Username != "alice" {
		t.Errorf("Username = %q, want %q", got.Username, "alice")
	}
	if got.PasswordHash != "hash-alice" {
		t.Errorf("PasswordHash = %q, want %q", got.PasswordHash, "hash-alice")
	}
	if got.ID == 0 {
		t.Error("ID should be assigned")
	}
	if got.CreatedAt.IsZero() {
		t.Error("CreatedAt should be populated")
	}
	exists, err := admin.AnyExists(db.DB)
	testutil.MustNoErr(t, err, "AnyExists after create")
	if !exists {
		t.Error("AnyExists should be true after insert")
	}
}

func TestCoverage_GetAdminUser_Miss(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, err := admin.Get(db.DB, "nobody")
	if err == nil {
		t.Error("Get miss should return error, got nil")
	}
}

func TestCoverage_CreateAdminUser_MultipleUsers(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testutil.MustNoErr(t, admin.Create(db.DB, "alice", "h1"), "create alice")
	testutil.MustNoErr(t, admin.Create(db.DB, "bob", "h2"), "create bob")
	a, err := admin.Get(db.DB, "alice")
	testutil.MustNoErr(t, err, "get alice")
	b, err := admin.Get(db.DB, "bob")
	testutil.MustNoErr(t, err, "get bob")
	if a.PasswordHash != "h1" {
		t.Errorf("alice hash = %q, want %q", a.PasswordHash, "h1")
	}
	if b.PasswordHash != "h2" {
		t.Errorf("bob hash = %q, want %q", b.PasswordHash, "h2")
	}
	if a.ID == b.ID {
		t.Errorf("alice and bob should have distinct IDs (both = %d)", a.ID)
	}
}

func TestCoverage_UpdateAdminPassword(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testutil.MustNoErr(t, admin.Create(db.DB, "alice", "hash-old"), "Create")
	testutil.MustNoErr(t, admin.UpdatePassword(db.DB, "alice", "hash-new"), "UpdatePassword")
	got, err := admin.Get(db.DB, "alice")
	testutil.MustNoErr(t, err, "Get after update")
	if got.PasswordHash != "hash-new" {
		t.Errorf("PasswordHash = %q, want %q", got.PasswordHash, "hash-new")
	}
}

// TestCoverage_UpdateAdminPassword_TouchesOnlyTheNamedUser guards the WHERE
// clause. A missing or wrong predicate on an UPDATE against admin_users
// rewrites every admin's hash at once, which is silent — the caller still gets
// a nil error and the user who changed their password still logs in.
func TestCoverage_UpdateAdminPassword_TouchesOnlyTheNamedUser(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testutil.MustNoErr(t, admin.Create(db.DB, "alice", "h-alice"), "create alice")
	testutil.MustNoErr(t, admin.Create(db.DB, "bob", "h-bob"), "create bob")
	testutil.MustNoErr(t, admin.UpdatePassword(db.DB, "alice", "h-alice-new"), "UpdatePassword")
	b, err := admin.Get(db.DB, "bob")
	testutil.MustNoErr(t, err, "get bob")
	if b.PasswordHash != "h-bob" {
		t.Errorf("bob hash = %q, want it untouched at %q", b.PasswordHash, "h-bob")
	}
}

// TestCoverage_UpdateAdminPassword_UnknownUserIsNotAnError pins the deliberate
// choice at this layer: the caller has already fetched the row to verify the
// current password, and surfacing "no such user" from the update would leak
// account existence.
func TestCoverage_UpdateAdminPassword_UnknownUserIsNotAnError(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	if err := admin.UpdatePassword(db.DB, "nobody", "h"); err != nil {
		t.Errorf("UpdatePassword on a missing user returned %v, want nil", err)
	}
}
