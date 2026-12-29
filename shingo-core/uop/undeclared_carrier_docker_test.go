//go:build docker

package uop_test

import (
	"database/sql"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/payloads"
	"shingocore/uop"
)

// undeclared_carrier_docker_test.go — a produce stroke's rebind, counted from a
// station's log (effectsArm).
//
// The produce door records a carrier holding a payload its bin type is not
// declared to carry (bins.undeclared_carrier_at) rather than refusing it, the
// parts being in it already, so the /material-flags list is what tells anyone
// the bin cannot be fetched. The produce stroke's rebind is
// a payload write and can land on an undeclared payload, so it recomputes the
// flag in the UPDATE it already makes (bins.RecordProducedTx).

type undeclaredFixture struct {
	db        *store.DB
	fitsID    int64
	foreignID int64
	nodeID    int64
	nodeName  string
	declared  string // payload WITH payload_bin_types rows
	sparse    string // payload with NONE — the Springfield shape
}

func setupUndeclaredFixture(t *testing.T) undeclaredFixture {
	t.Helper()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)

	fits := &bins.BinType{Code: "UC-FITS"}
	testutil.MustNoErr(t, db.CreateBinType(fits), "create UC-FITS")
	foreign := &bins.BinType{Code: "UC-FOREIGN"}
	testutil.MustNoErr(t, db.CreateBinType(foreign), "create UC-FOREIGN")

	declared := &payloads.Payload{Code: "UC-DECLARED", UOPCapacity: 100}
	testutil.MustNoErr(t, payloads.Create(db.DB, declared), "create declared payload")
	testutil.MustNoErr(t, db.SetPayloadBinTypes(declared.ID, []int64{fits.ID}), "declare bin types")

	// THE SPARSE PAYLOAD HAS NO ROWS AT ALL, which is 127 of Springfield's 128.
	sparse := &payloads.Payload{Code: "UC-SPARSE", UOPCapacity: 100}
	testutil.MustNoErr(t, payloads.Create(db.DB, sparse), "create sparse payload")

	return undeclaredFixture{
		db: db, fitsID: fits.ID, foreignID: foreign.ID, nodeID: sd.StorageNode.ID, nodeName: sd.StorageNode.Name,
		declared: declared.Code, sparse: sparse.Code,
	}
}

// binOfType makes an EMPTY carrier of the given type at the storage node.
func (f undeclaredFixture) binOfType(t *testing.T, label string, binTypeID int64) int64 {
	t.Helper()
	b := &bins.Bin{BinTypeID: binTypeID, Label: label, NodeID: &f.nodeID, Status: "available"}
	testutil.MustNoErr(t, f.db.CreateBin(b), "create bin "+label)
	return b.ID
}

func (f undeclaredFixture) flaggedAt(t *testing.T, binID int64) *time.Time {
	t.Helper()
	var at sql.NullTime
	testutil.MustNoErr(t, f.db.DB.QueryRow(
		`SELECT undeclared_carrier_at FROM bins WHERE id=$1`, binID).Scan(&at),
		"read undeclared_carrier_at")
	if !at.Valid {
		return nil
	}
	return &at.Time
}

// TestProduceTickRebind_FlagsAnUndeclaredCarrier. The identity binding writes
// the payload a press is physically filling the carrier with, which is stronger
// evidence than any label typed at a load screen — and can be a payload the
// carrier is not declared for. The rebind is a payload write, so the finding is
// recomputed with it.
//
// Counting is not affected: the rebind exists so a produce count does not
// freeze on a label disagreement. The flag is a finding, not a gate.
func TestProduceTickRebind_FlagsAnUndeclaredCarrier(t *testing.T) {
	t.Parallel()
	f := setupUndeclaredFixture(t)
	manifest := service.NewBinManifestService(f.db, service.EpochAnnounce{})
	svc := uop.NewInventoryDeltaService(f.db, manifest)

	// A carrier of the WRONG type, labelled with the sparse payload (so it
	// starts unflagged — no rule to break), then rebound by a produce tick onto
	// the declared payload, which its type is not among.
	binID := f.binOfType(t, "UC-REBIND", f.foreignID)
	testutil.MustNoErr(t, manifest.RecordProducedBinFromTemplate(binID, f.sparse, nil, "", nil, nil), "seed load")
	if at := f.flaggedAt(t, binID); at != nil {
		t.Fatalf("seed carrier is already flagged at %v — the sparse payload has no rule", *at)
	}

	countedAt(t, f.db, svc, binID, f.nodeID, f.nodeName).stroke(effectStroke{protocol.ReasonProduceTick, f.declared, 5})

	got, err := f.db.GetBin(binID)
	testutil.MustNoErr(t, err, "re-read bin")
	if got.PayloadCode != f.declared {
		t.Fatalf("rebind did not take: payload=%q want %q", got.PayloadCode, f.declared)
	}
	if f.flaggedAt(t, binID) == nil {
		t.Error("a produce tick rebound this carrier onto a payload its bin type is not " +
			"declared to carry, and left it unflagged. Every sourcing reader refuses it " +
			"from this moment; without the flag nothing says so until the next finalize.")
	}
}

// TestProduceTickRebind_ClearsAStaleFinding is the other direction, and the
// half that is easy to leave out. A rebind onto a payload the carrier IS
// declared for makes the bin correct, so the finding has to go in the same
// statement — a flag that only ever sets is a list that only ever grows.
func TestProduceTickRebind_ClearsAStaleFinding(t *testing.T) {
	t.Parallel()
	f := setupUndeclaredFixture(t)
	manifest := service.NewBinManifestService(f.db, service.EpochAnnounce{})
	svc := uop.NewInventoryDeltaService(f.db, manifest)

	// Start flagged: a wrong-type carrier loaded with the declared payload.
	// Then a produce tick rebinds it onto the sparse payload, which constrains
	// nothing — so the carrier is correct and the finding must go.
	binID := f.binOfType(t, "UC-REBIND-HEAL", f.foreignID)
	testutil.MustNoErr(t, manifest.RecordProducedBinFromTemplate(binID, f.declared, nil, "", nil, nil), "seed load")
	if f.flaggedAt(t, binID) == nil {
		t.Fatal("seed load did not flag")
	}

	countedAt(t, f.db, svc, binID, f.nodeID, f.nodeName).stroke(effectStroke{protocol.ReasonProduceTick, f.sparse, 5})

	if at := f.flaggedAt(t, binID); at != nil {
		t.Errorf("the finding survived a rebind onto a payload with no declared "+
			"carriers (flagged at %v). No declaration means no rule, so there is "+
			"nothing left to find.", *at)
	}
}
