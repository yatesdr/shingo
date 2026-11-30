//go:build docker

package bins_test

import (
	"testing"

	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
)

// offSpecStatus is deliberately not a domain constant. It stands for the
// incident-recovery values the schema permits, and pins the fail-closed
// behaviour: an unrecognised status must be sourceable in NEITHER language.
const offSpecStatus = domain.BinStatus("quarantine")

// TestSourceableStatus_GoSQLAgree pins domain.BinStatus.Sourceable (Go) and
// bins.SourceableStatusSQL (SQL), one rule written twice because sourcing
// decides membership in both languages (the pure predicates in Go, the scoped
// readers in SQL), over every status of the enum and one from outside it: the
// status column has no CHECK constraint and write-time validation is deferred,
// so an off-spec value is representable and both sides must agree on it too. A
// new status fails it until it is classified on both sides. It sits in bins_test
// because internal/testdb imports store/bins.
func TestSourceableStatus_GoSQLAgree(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)

	cases := []domain.BinStatus{
		domain.BinStatusAvailable,
		domain.BinStatusStaged,
		domain.BinStatusFlagged,
		domain.BinStatusMaintenance,
		domain.BinStatusRetired,
		offSpecStatus,
	}

	for _, status := range cases {
		status := status
		t.Run(string(status), func(t *testing.T) {
			b := &bins.Bin{
				BinTypeID: sd.BinType.ID,
				Label:     "SOURCEABLE-" + string(status),
				Status:    status,
				NodeID:    &sd.StorageNode.ID,
			}
			if err := db.CreateBin(b); err != nil {
				t.Fatalf("create bin with status %q: %v", status, err)
			}

			// The SQL side, evaluated exactly as a scoped reader composes it:
			// the fragment appended to a WHERE over the bins table aliased `b`.
			var sqlSourceable bool
			q := `SELECT EXISTS (SELECT 1 FROM bins b WHERE b.id = $1 AND ` +
				bins.SourceableStatusSQL + `)`
			if err := db.DB.QueryRow(q, b.ID).Scan(&sqlSourceable); err != nil {
				t.Fatalf("evaluate SourceableStatusSQL for %q: %v", status, err)
			}

			goSourceable := status.Sourceable()

			if goSourceable != sqlSourceable {
				t.Errorf("status %q: Go Sourceable()=%v but SourceableStatusSQL=%v — "+
					"the two spellings of one rule have drifted; update both",
					status, goSourceable, sqlSourceable)
			}

			// BlocksPickup is defined as the inverse and is what the pure
			// predicates actually call, so pin the relationship too.
			if status.BlocksPickup() == goSourceable {
				t.Errorf("status %q: BlocksPickup()=%v is not the inverse of Sourceable()=%v",
					status, status.BlocksPickup(), goSourceable)
			}
		})
	}
}

// TestSourceableStatus_OffSpecFailsClosed states the fail-closed default on its
// own, so the reason survives even if the table above is edited: a status nobody
// has classified must not become sourceable by accident.
func TestSourceableStatus_OffSpecFailsClosed(t *testing.T) {
	t.Parallel()
	if offSpecStatus.Sourceable() {
		t.Errorf("off-spec status %q is sourceable — the allow-list has become a "+
			"reject-list and an unrecognised status now admits by default", offSpecStatus)
	}
}
