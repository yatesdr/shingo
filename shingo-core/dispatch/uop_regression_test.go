//go:build docker

package dispatch

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// UOP regression tests: the post-fix contract for UOP bugs. On a partial release
// (positive remaining_uop), SyncOrClearForReleased rewrites the bin's manifest to
// match the line's view, listing the payload template's part numbers with no qty:
//
//	{"items":[{"catid": <payload_manifest.part_number>}, ...]}
//
// The fixtures use a payload whose code and part number differ, since a fixture
// that spells them the same cannot tell which one the code wrote.

// A removal order resetting the line's UOP is the Edge's, and so is the test:
// handleNormalReplenishment does not touch the line's UOP, a removal order's
// delivery is gated out on the Edge's delivered side, and shingo-edge/engine
// TestRuntimeBinding_RemovalOnlyOrderDoesNotResetCache pins it.

// payloadWithDistinctPart creates a payload whose code and whose one template part
// number are deliberately different strings, and returns the payload and the part
// number its manifest must name. SetupStandardData's shared payload ("PART-A", no
// template lines) has no part number to reconstruct from and a code that reads
// like one.
func payloadWithDistinctPart(t *testing.T, db *store.DB, tag string) (*payloads.Payload, string) {
	t.Helper()
	p := &payloads.Payload{Code: tag + "-PAYLOAD", UOPCapacity: 1000, Description: tag + " (test)"}
	testutil.MustNoErr(t, db.CreatePayload(p), "create payload")
	part := tag + "-PART-1"
	testutil.MustNoErr(t, db.CreatePayloadManifestItem(&payloads.ManifestItem{
		PayloadID: p.ID, PartNumber: part, PartsPerCycle: 1,
	}, ""), "create template line")
	return p, part
}

// TestRegression_15_PartialBackReconstructsManifest pins the manifest content a
// partial release writes (TestHandleOrderRelease_RemainingUOPPositiveSyncsUOP
// only asserts it is non-nil): the released qty, reconstructed from payload_code
// and remaining_uop under the single-payload normalization assumption.
//
// Scar: the reconstruction wrote the payload code into catid; nothing matches a
// payload code against a part number, so every partial-release bin resolved to a
// per-cycle ratio of zero and booked nothing to the CMS ledger for a real move.
func TestRegression_15_PartialBackReconstructsManifest(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)
	bp, wantPart := payloadWithDistinctPart(t, db, "REG15-POS")

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	_, bin := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-reg15-pos", "BIN-REG15-POS")

	partial := 800
	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID:    "uuid-reg15-pos",
		RemainingUOP: &partial,
	})

	got, _ := db.GetBin(bin.ID)
	if got.UOPRemaining != 800 {
		t.Errorf("UOPRemaining = %d, want 800", got.UOPRemaining)
	}
	if got.PayloadCode != bp.Code {
		t.Errorf("PayloadCode = %q, want %q", got.PayloadCode, bp.Code)
	}
	if got.Manifest == nil {
		t.Fatal("Manifest = nil; want reconstructed single-payload manifest")
	}

	// Strengthened assertion: parse the manifest and check item shape.
	parsed, err := got.ParseManifest()
	if err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	if len(parsed.Items) != 1 {
		t.Fatalf("manifest items = %d, want 1 (single-payload normalization)", len(parsed.Items))
	}
	item := parsed.Items[0]
	if item.PartNumber != wantPart {
		t.Errorf("manifest item part number = %q, want %q (the template's part_number). A payload "+
			"code here matches no part number, so the bin books nothing to CMS.",
			item.PartNumber, wantPart)
	}
	// The line carries no count of its own; uop_remaining, asserted above, is
	// the count. A second copy is exactly the staleness this reconstruction
	// existed to paper over.
	if strings.Contains(*got.Manifest, `"qty"`) {
		t.Errorf("reconstructed manifest carries a qty key: %s", *got.Manifest)
	}
}

// TestRegression_15_PartialBackFallbackReconstructsManifest is the source-
// node fallback variant of #15. When ApplyComplexPlan missed populating
// order.BinID, HandleOrderRelease locates the bin by source-node lookup
// and calls SyncOrClearForReleasedNoOwner. The reconstruction must apply
// on the fallback path too — otherwise we patch one path and leave the
// safety-net path stale.
func TestRegression_15_PartialBackFallbackReconstructsManifest(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)
	bp, wantPart := payloadWithDistinctPart(t, db, "REG15-FB")

	bin := &bins.Bin{BinTypeID: 1, Label: "BIN-REG15-FB-PART", NodeID: &lineNode.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
	preManifest := `{"items":[{"catid":"` + bp.Code + `","qty":100}]}`
	testutil.MustNoErr(t, db.SetBinManifest(bin.ID, preManifest, bp.Code, 100), "set manifest")

	order := &orders.Order{
		EdgeUUID:     "uuid-reg15-fb-partial",
		StationUID:   "line-1",
		OrderType:    OrderTypeComplex,
		Status:       StatusStaged,
		Quantity:     1,
		SourceNode:   lineNode.Name,
		DeliveryNode: "OUTBOUND-DEST",
		PayloadCode:  bp.Code,
		StepsJSON:    `[{"action":"wait","node":"` + lineNode.Name + `"},{"action":"pickup","node":"` + lineNode.Name + `"},{"action":"dropoff","node":"OUTBOUND-DEST"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order") // born staged: CreateOrder writes the status given

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	partial := 37
	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID:    "uuid-reg15-fb-partial",
		RemainingUOP: &partial,
	})

	got, _ := db.GetBin(bin.ID)
	if got.UOPRemaining != partial {
		t.Errorf("UOPRemaining = %d, want %d", got.UOPRemaining, partial)
	}
	if got.Manifest == nil {
		t.Fatal("Manifest = nil; want reconstructed single-payload manifest")
	}

	parsed, err := got.ParseManifest()
	if err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	if len(parsed.Items) != 1 {
		t.Fatalf("manifest items = %d, want 1", len(parsed.Items))
	}
	item := parsed.Items[0]
	if item.PartNumber != wantPart {
		t.Errorf("manifest item part number = %q, want %q (the template's part_number)",
			item.PartNumber, wantPart)
	}

	// The pre-release manifest this test seeds carries qty=100. The
	// reconstruction must replace it, and the replacement carries no qty at
	// all — so the presence of the key is now the whole assertion, and it
	// catches "reconstruction never fired" more directly than reading the
	// value ever did.
	if strings.Contains(*got.Manifest, `"qty"`) {
		t.Errorf("manifest still carries a qty key (pre-release was 100); reconstruction did not fire: %s", *got.Manifest)
	}
}

// TestRegression_ProduceIngestUsesRuntimeNotTemplate pins that produce ingest
// (ApplyIngestManifest) writes the operator-measured runtime UOP (carried in
// OrderIngestRequest.Quantity from the Edge's produce_plan.go) to
// bins.uop_remaining, not the payload template's UOPCapacity: a finalize that
// captured 47 cycles on a 100-capacity template writes 47. Bins plus buckets
// should equal the physical total.
func TestRegression_ProduceIngestUsesRuntimeNotTemplate(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, _, bp := testdb.SetupTestData(t, db)

	bp.UOPCapacity = 100
	testutil.MustNoErr(t, db.UpdatePayload(bp), "update payload uop capacity")

	bt, _ := db.GetBinTypeByCode("DEFAULT")
	testutil.MustNoErr(t, db.SetPayloadBinTypes(bp.ID, []int64{bt.ID}), "set payload bin types")

	produceNode := &nodes.Node{Name: "PRODUCE-RUN", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(produceNode), "create produce node")

	bin := &bins.Bin{BinTypeID: bt.ID, Label: "BIN-RUN-1", NodeID: &produceNode.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	const operatorMeasured = 47
	d.HandleOrderIngest(testEnvelope(), &protocol.OrderIngestRequest{
		OrderUUID:   "uuid-ingest-runtime",
		PayloadCode: bp.Code,
		BinLabel:    "BIN-RUN-1",
		SourceNode:  produceNode.Name,
		Quantity:    operatorMeasured,
		Manifest: []protocol.IngestManifestItem{
			{PartNumber: bp.Code, Quantity: operatorMeasured, Description: bp.Code},
		},
	})

	got, err := db.GetBin(bin.ID)
	if err != nil {
		t.Fatalf("get bin: %v", err)
	}
	if got.UOPRemaining != operatorMeasured {
		t.Errorf("bin.UOPRemaining = %d, want %d (operator-measured runtime, not tmpl.UOPCapacity=%d)",
			got.UOPRemaining, operatorMeasured, bp.UOPCapacity)
	}
	if got.UOPRemaining == bp.UOPCapacity {
		t.Errorf("bin.UOPRemaining picked up tmpl.UOPCapacity=%d; pre-Phase-0d bug regressed",
			bp.UOPCapacity)
	}
}
