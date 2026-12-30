//go:build docker

package dispatch

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
	"shingocore/store/stationlog"
	"shingocore/uop"
)

// produce_ingest_s1b_docker_test.go — the release-time produce ingest. The Edge
// finalizes a departing produce bin at the operator's RELEASE and ships its count
// with no manifest lines and the bin's epoch; Core resolves the payload's template,
// stamps the Edge's count, and applies the ingest only to the life of the bin it
// counted.

// s1bIngestFixture is a produce node with one bin on it, a payload with a
// template line and a capacity the count must not be confused with.
func s1bIngestFixture(t *testing.T) (*Dispatcher, *bins.Bin, *payloads.Payload) {
	t.Helper()
	db := testDB(t)
	_, _, bp := testdb.SetupTestData(t, db)
	bp.UOPCapacity = 100
	testutil.MustNoErr(t, db.UpdatePayload(bp), "payload capacity")
	testutil.MustNoErr(t, db.CreatePayloadManifestItem(&payloads.ManifestItem{
		PayloadID: bp.ID, PartNumber: "PART-X-TEMPLATE", PartsPerCycle: 1,
	}, ""), "template line")
	bt, err := db.GetBinTypeByCode("DEFAULT")
	testutil.MustNoErr(t, err, "default bin type")
	testutil.MustNoErr(t, db.SetPayloadBinTypes(bp.ID, []int64{bt.ID}), "payload bin types")
	node := &nodes.Node{Name: "SYN-PRESS-S1B", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(node), "create node")
	bin := &bins.Bin{BinTypeID: bt.ID, Label: "SYN-BIN-S1B", NodeID: &node.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	return d, got, bp
}

// No lines: Core resolves the template and stamps the Edge's count, not the
// payload's capacity.
func TestS1bIngest_NoLinesStampsTheCount(t *testing.T) {
	t.Parallel()
	d, bin, bp := s1bIngestFixture(t)
	d.HandleOrderIngest(testEnvelope(), &protocol.OrderIngestRequest{
		OrderUUID: "uuid-s1b-nolines", PayloadCode: bp.Code, BinID: bin.ID, BinEpoch: bin.DeltaEpoch,
		SourceNode: "SYN-PRESS-S1B", Quantity: 47,
	})
	got, err := d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	if got.UOPRemaining != 47 {
		t.Errorf("uop_remaining = %d, want 47 (the Edge's count, not capacity %d)", got.UOPRemaining, bp.UOPCapacity)
	}
	if !got.ManifestConfirmed {
		t.Error("the produced bin's manifest is not confirmed")
	}
	m, err := got.ParseManifest()
	testutil.MustNoErr(t, err, "parse manifest")
	if len(m.Items) != 1 || m.Items[0].PartNumber != "PART-X-TEMPLATE" {
		t.Errorf("manifest = %+v, want the template's one line", m.Items)
	}
}

// TestApplyIngestManifest_ZeroIsEmptyNegativeRefused: a 0 count is an empty bin on
// both branches (no lines, and lines), never the payload's capacity; a negative
// count is refused and the bin is not touched.
func TestApplyIngestManifest_ZeroIsEmptyNegativeRefused(t *testing.T) {
	t.Parallel()
	for _, lines := range []bool{false, true} {
		d, bin, bp := s1bIngestFixture(t)
		req := func(q int64) *protocol.OrderIngestRequest {
			r := &protocol.OrderIngestRequest{
				OrderUUID: "uuid-s1b-zero", PayloadCode: bp.Code, BinID: bin.ID, BinEpoch: bin.DeltaEpoch,
				SourceNode: "SYN-PRESS-S1B", Quantity: q,
			}
			if lines {
				r.Manifest = []protocol.IngestManifestItem{{PartNumber: "PART-X-TEMPLATE", Quantity: q}}
			}
			return r
		}
		lerr := d.lifecycle.ApplyIngestManifest("", req(-5))
		if lerr == nil || lerr.Code != "invalid_quantity" {
			t.Fatalf("lines=%v: a negative ingest = %+v, want invalid_quantity", lines, lerr)
		}
		got, err := d.db.GetBin(bin.ID)
		testutil.MustNoErr(t, err, "read bin")
		if got.PayloadCode != "" || got.UOPRemaining != 0 {
			t.Errorf("lines=%v: a refused ingest wrote the bin: payload %q uop %d", lines, got.PayloadCode, got.UOPRemaining)
		}
		if lerr := d.lifecycle.ApplyIngestManifest("", req(0)); lerr != nil {
			t.Fatalf("lines=%v: a 0 ingest: %+v", lines, lerr)
		}
		got, err = d.db.GetBin(bin.ID)
		testutil.MustNoErr(t, err, "read bin")
		if got.UOPRemaining != 0 || got.PayloadCode != bp.Code {
			t.Errorf("lines=%v: a 0 ingest booked %s at %d, want %s at 0 (empty, not the capacity %d)",
				lines, got.PayloadCode, got.UOPRemaining, bp.Code, bp.UOPCapacity)
		}
	}
}

// A stale epoch: the bin was emptied or re-bound after the Edge counted it.
// Refused, the bin unchanged, and an audit row names it.
func TestS1bIngest_StaleEpochIsRefusedWithAnAuditRow(t *testing.T) {
	t.Parallel()
	d, bin, bp := s1bIngestFixture(t)
	d.HandleOrderIngest(testEnvelope(), &protocol.OrderIngestRequest{
		OrderUUID: "uuid-s1b-stale", PayloadCode: bp.Code, BinID: bin.ID, BinEpoch: bin.DeltaEpoch + 5,
		SourceNode: "SYN-PRESS-S1B", Quantity: 47,
	})
	got, err := d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	if got.UOPRemaining != bin.UOPRemaining || got.ManifestConfirmed != bin.ManifestConfirmed || got.DeltaEpoch != bin.DeltaEpoch {
		t.Errorf("a stale ingest changed the bin: before uop=%d confirmed=%v epoch=%d, after uop=%d confirmed=%v epoch=%d",
			bin.UOPRemaining, bin.ManifestConfirmed, bin.DeltaEpoch, got.UOPRemaining, got.ManifestConfirmed, got.DeltaEpoch)
	}
	var n int
	testutil.MustNoErr(t, d.db.QueryRow(`SELECT COUNT(*) FROM bin_uop_ledger WHERE bin_id=$1 AND op=$2`,
		bin.ID, "ingest_stale_epoch_refused").Scan(&n), "audit rows")
	if n != 1 {
		t.Errorf("ingest_stale_epoch_refused rows = %d, want 1", n)
	}
}

// Absent epoch (the manual HTTP door): applied.
func TestS1bIngest_AbsentEpochApplies(t *testing.T) {
	t.Parallel()
	d, bin, bp := s1bIngestFixture(t)
	d.HandleOrderIngest(testEnvelope(), &protocol.OrderIngestRequest{
		OrderUUID: "uuid-s1b-absent", PayloadCode: bp.Code, BinID: bin.ID,
		SourceNode: "SYN-PRESS-S1B", Quantity: 12,
	})
	got, err := d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	if got.UOPRemaining != 12 || !got.ManifestConfirmed {
		t.Errorf("absent-epoch ingest: uop=%d confirmed=%v, want 12 true", got.UOPRemaining, got.ManifestConfirmed)
	}
}

// The part is what the bin was counted as. Strokes between a changeover's swap
// and its cutover count under the outgoing style onto the carrier fetched for
// the incoming one; that carrier then leaves on an order of the incoming part.
// The release ships the incoming part's name with the count, and the bin, bound
// to the counted part by its first tick, keeps it: the count applies, the label
// does not change.
func TestS1bIngest_ABinKeepsThePartItWasCountedAs(t *testing.T) {
	t.Parallel()
	d, bin, bp := s1bIngestFixture(t)
	counted := &payloads.Payload{Code: "SYN-S1B-COUNTED", UOPCapacity: 100}
	testutil.MustNoErr(t, d.db.CreatePayload(counted), "the counted part")
	testutil.MustNoErr(t, d.db.CreatePayloadManifestItem(&payloads.ManifestItem{
		PayloadID: counted.ID, PartNumber: "PART-COUNTED-TEMPLATE", PartsPerCycle: 1,
	}, ""), "its template line")
	testutil.MustNoErr(t, d.db.SetBinManifest(bin.ID, `{"items":[{"part_number":"PART-COUNTED-TEMPLATE"}]}`, counted.Code, 3),
		"the first tick binds the counted part")
	bound, err := d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	d.HandleOrderIngest(testEnvelope(), &protocol.OrderIngestRequest{
		OrderUUID: "uuid-s1b-counted", PayloadCode: bp.Code, BinID: bin.ID, BinEpoch: bound.DeltaEpoch,
		SourceNode: "SYN-PRESS-S1B", Quantity: 20,
	})
	got, err := d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	if got.PayloadCode != counted.Code || got.UOPRemaining != 20 || !got.ManifestConfirmed {
		t.Errorf("after the release: part=%s uop=%d confirmed=%v, want %s 20 true (the counted part, the shipped count)",
			got.PayloadCode, got.UOPRemaining, got.ManifestConfirmed, counted.Code)
	}
}

// An empty bin of another part, filled at a production position. The bin is
// labelled SYN-S1B-OLD at 0, as a consume style leaves one; the first stroke
// counted from the station's log names the claim's part (the draw's part), and
// its bind relabels the bin at 0 without a recount flag. The release ships the
// claim's part with the count: the bin ends as the claim's part at that count.
func TestS1bIngest_AnEmptyBinOfAnotherPartShipsAsThePartItWasFilledWith(t *testing.T) {
	t.Parallel()
	d, bin, bp := s1bIngestFixture(t)
	old := &payloads.Payload{Code: "SYN-S1B-OLD", UOPCapacity: 100}
	testutil.MustNoErr(t, d.db.CreatePayload(old), "the other part")
	testutil.MustNoErr(t, d.db.SetBinManifest(bin.ID, `{"items":[{"part_number":"PART-OLD-TEMPLATE"}]}`, old.Code, 0),
		"the bin, labelled the other part, at 0")
	effects := uop.NewInventoryDeltaService(d.db, service.NewBinManifestService(d.db, service.EpochAnnounce{}))
	tx, err := d.db.Begin()
	testutil.MustNoErr(t, err, "begin the count")
	_, err = effects.CountedTx(tx, stationlog.Change{Station: "SYN-STATION", Era: 1, ID: 1, Kind: "draw",
		Reason: protocol.ReasonProduceTick, Part: bp.Code, Cart: bin.ID, Payload: old.Code, Before: 0, After: 1})
	testutil.MustNoErr(t, err, "the first stroke's effects")
	testutil.MustNoErr(t, tx.Commit(), "commit the count")
	bound, err := d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	d.HandleOrderIngest(testEnvelope(), &protocol.OrderIngestRequest{
		OrderUUID: "uuid-s1b-filled", PayloadCode: bp.Code, BinID: bin.ID, BinEpoch: bound.DeltaEpoch,
		SourceNode: "SYN-PRESS-S1B", Quantity: 40,
	})
	got, err := d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	var flagged bool
	testutil.MustNoErr(t, d.db.QueryRow(`SELECT anomaly_at IS NOT NULL FROM bins WHERE id=$1`, bin.ID).Scan(&flagged),
		"the recount flag")
	if got.PayloadCode != bp.Code || got.UOPRemaining != 40 || !got.ManifestConfirmed || flagged {
		t.Errorf("after the release: part=%s uop=%d confirmed=%v flagged=%v, want %s 40 true false (the part it "+
			"was filled with, the shipped count, no recount)", got.PayloadCode, got.UOPRemaining, got.ManifestConfirmed,
			flagged, bp.Code)
	}
}

// s1bLift is the robot's pickup off the press (bins.LiftToTransitTx): a seat
// lift, which ends no generation.
func s1bLift(t *testing.T, d *Dispatcher, binID int64) {
	t.Helper()
	transit, err := d.db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "transit node")
	tx, err := d.db.Begin()
	testutil.MustNoErr(t, err, "begin lift")
	defer func() { _ = tx.Rollback() }()
	_, err = d.db.LiftBinToTransitTx(tx, binID, transit.ID, time.Now().UTC())
	testutil.MustNoErr(t, err, "lift")
	testutil.MustNoErr(t, tx.Commit(), "commit lift")
}

// s1bPlace sets the bin down (store.PlaceBinTx, the one placement).
func s1bPlace(t *testing.T, d *Dispatcher, binID int64, name string) {
	t.Helper()
	n := &nodes.Node{Name: name, Enabled: true}
	testutil.MustNoErr(t, d.db.CreateNode(n), "create "+name)
	tx, err := d.db.Begin()
	testutil.MustNoErr(t, err, "begin place")
	defer func() { _ = tx.Rollback() }()
	_, err = d.db.PlaceBinTx(tx, store.BinPlacement{BinID: binID, ToNodeID: n.ID})
	testutil.MustNoErr(t, err, "place")
	testutil.MustNoErr(t, tx.Commit(), "commit place")
}

// An ingest that reaches Core after the robot lifted the finished bin off the
// press and set it down applies: the lift ends no generation, so the ingest is
// at the bin's. After a reset there, an ingest a generation behind is refused.
func TestS1bIngest_AnIngestAfterTheLiftAppliesAndOneAGenerationBehindIsRefused(t *testing.T) {
	t.Parallel()
	d, bin, bp := s1bIngestFixture(t)
	s1bLift(t, d, bin.ID)
	s1bPlace(t, d, bin.ID, "SYN-MARKET-S1B")
	d.HandleOrderIngest(testEnvelope(), &protocol.OrderIngestRequest{
		OrderUUID: "uuid-s1b-landed", PayloadCode: bp.Code, BinID: bin.ID, BinEpoch: bin.DeltaEpoch,
		SourceNode: "SYN-PRESS-S1B", Quantity: 31,
	})
	got, err := d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	if got.UOPRemaining != 31 || !got.ManifestConfirmed {
		t.Errorf("an ingest after the lift and the landing: uop=%d confirmed=%v, want 31 true", got.UOPRemaining, got.ManifestConfirmed)
	}

	_, err = d.db.Exec(`UPDATE bins SET delta_epoch=delta_epoch+1 WHERE id=$1`, bin.ID)
	testutil.MustNoErr(t, err, "a reset (the bump bumpEpochRaw runs)")
	reset, err := d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	d.HandleOrderIngest(testEnvelope(), &protocol.OrderIngestRequest{
		OrderUUID: "uuid-s1b-reset", PayloadCode: bp.Code, BinID: bin.ID, BinEpoch: reset.DeltaEpoch - 1,
		SourceNode: "SYN-PRESS-S1B", Quantity: 9,
	})
	got, err = d.db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	if got.UOPRemaining != 31 {
		t.Errorf("an ingest a reset's generation behind: uop=%d, want 31 (refused)", got.UOPRemaining)
	}
}
