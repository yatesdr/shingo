//go:build docker

package registry_test

import (
	"database/sql"
	"testing"

	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/registry"
)

// Self-introduction: an edge may say it exists; a person says what it is. The
// hazard of a self-registering edge is collision, not creation: a minted uid
// reaches no other station's row, and these tests are why creation is safe.

func mustIntroduce(t *testing.T, db *store.DB, uid, host string) *registry.Edge {
	t.Helper()
	e, err := registry.Introduce(db.DB, uid, host, "v-test")
	if err != nil {
		t.Fatalf("Introduce(%s): %v", uid, err)
	}
	return e
}

// TestIntroduce_LandsUnclaimedAndDistinguishable pins that a self-introduced
// station is visibly not an enrollment: it lands unclaimed and unnamed. A
// row an operator could not tell from one they created would let an
// unregistered machine silently become a station, so the assertion is on the
// marks, not on a row existing.
func TestIntroduce_LandsUnclaimedAndDistinguishable(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	e := mustIntroduce(t, db, "stn-aaaaaaaaaaaaaaaa", "pi-new")

	got, err := registry.GetByUID(db.DB, e.StationUID)
	if err != nil {
		t.Fatalf("GetByUID: %v", err)
	}
	if got.ClaimedAt != nil {
		t.Fatalf("claimed_at = %v, want NULL — an introduced station must be visibly "+
			"unacknowledged, which is the entire difference from the deleted auto-enroll branch",
			got.ClaimedAt)
	}
	if got.DisplayName != "" {
		t.Errorf("display_name = %q, want empty — a name is what a human supplies, and "+
			"defaulting one here would make an unclaimed row read as an accounted-for station",
			got.DisplayName)
	}
}

// TestIntroduce_CannotTakeOverAnotherStation pins that a second box introducing
// itself with an established station's uid is refused and leaves the station's
// name and claim as they were: the database enforces the uid's uniqueness
// rather than trusting the draw.
//
// Scar: the station id was derived from two struct defaults, so every
// unconfigured edge produced 'plant-a.line-1' and two of them took turns
// owning one row.
func TestIntroduce_CannotTakeOverAnotherStation(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	// A real, claimed station with history attached to it.
	const established = "stn-established00"
	if _, err := registry.Enroll(db.DB, established, "SPRINGFIELD / LINE 1"); err != nil {
		t.Fatalf("Enroll: %v", err)
	}

	// A second box introduces itself with THE SAME uid — the collision case.
	if _, err := registry.Introduce(db.DB, established, "pi-imposter", "v-test"); err == nil {
		t.Fatal("Introduce succeeded against an existing station uid — it must never be able " +
			"to create or overwrite a row that already exists; that is the take-turns defect")
	}

	// The established station is untouched: same name, still claimed.
	got, err := registry.GetByUID(db.DB, established)
	if err != nil {
		t.Fatalf("GetByUID: %v", err)
	}
	if got.DisplayName != "SPRINGFIELD / LINE 1" {
		t.Fatalf("display_name = %q — an introduce reached an established station's row",
			got.DisplayName)
	}
	if got.ClaimedAt == nil {
		t.Fatal("claimed_at went NULL — an introduce un-acknowledged an established station")
	}
}

// TestClaim_IsTheHumanAnswerAndIsOneWay pins that claiming records the act, not
// the state.
func TestClaim_IsTheHumanAnswerAndIsOneWay(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	e := mustIntroduce(t, db, "stn-bbbbbbbbbbbbbbbb", "pi-new")

	ok, err := registry.Claim(db.DB, e.StationUID, "WELD CELL 2")
	if err != nil || !ok {
		t.Fatalf("Claim: ok=%v err=%v", ok, err)
	}
	claimed, err := registry.GetByUID(db.DB, e.StationUID)
	if err != nil {
		t.Fatalf("GetByUID: %v", err)
	}
	if claimed.ClaimedAt == nil {
		t.Fatal("claimed_at still NULL after Claim")
	}
	if claimed.DisplayName != "WELD CELL 2" {
		t.Fatalf("display_name = %q, want %q", claimed.DisplayName, "WELD CELL 2")
	}

	// A later rename must not disturb the acknowledgement: the question
	// claimed_at answers is "did anybody ever look", not "what is it called".
	first := *claimed.ClaimedAt
	if _, err := registry.SetDisplayName(db.DB, e.StationUID, "WELD CELL TWO"); err != nil {
		t.Fatalf("SetDisplayName: %v", err)
	}
	after, err := registry.GetByUID(db.DB, e.StationUID)
	if err != nil {
		t.Fatalf("GetByUID: %v", err)
	}
	if after.ClaimedAt == nil || !after.ClaimedAt.Equal(first) {
		t.Fatalf("claimed_at moved on rename: %v -> %v", first, after.ClaimedAt)
	}
}

// TestRegister_DoesNotClearTheClaim is why claimed_at is its own column:
// Register writes status 'active' on every register, so an acknowledgement
// kept in status would be erased by the next one.
func TestRegister_DoesNotClearTheClaim(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	e := mustIntroduce(t, db, "stn-cccccccccccccccc", "pi-new")
	if _, err := registry.Claim(db.DB, e.StationUID, "NAMED"); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := registry.Register(db.DB, e.StationUID, "pi-new", "inst-1", "v2", "", sql.NullInt64{}); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	got, err := registry.GetByUID(db.DB, e.StationUID)
	if err != nil {
		t.Fatalf("GetByUID: %v", err)
	}
	if got.ClaimedAt == nil {
		t.Fatal("registering un-claimed the station — claimed_at must survive registration, " +
			"which is the whole reason it is not a status value")
	}
	if got.DisplayName != "NAMED" {
		t.Fatalf("display_name = %q after registers, want NAMED", got.DisplayName)
	}
}
