//go:build docker

package dispatch

import (
	"encoding/json"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
	"shingocore/store/stationlog"
)

// TestEvacBindsResidentOffStyleBin pins that an evac/removal pickup binds whatever
// bin is resident at its line node, even when that bin's payload differs from the
// order's (active-style) tag, and leaves the bin's recorded payload untouched:
// accounting is by the bin's real payload.
//
// Scar: at Springfield a reserve filtered the removal by order.PayloadCode, so a
// stale off-style leftover bin never matched and the evac wedged holding nothing.
func TestEvacBindsResidentOffStyleBin(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	superNode := &nodes.Node{Name: "EVAC-OFFSTYLE-SUPER", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(superNode), "create super node")

	// The resident bin at the line is an OFF-STYLE leftover — its payload differs
	// from bp.Code, which is the order's active-style tag. UOP 0 (consumed), like
	// the real SPR bin.
	const offStyle = "SYN-PART02G.10"
	residentBin := &bins.Bin{BinTypeID: 1, Label: "EVAC-RESIDENT", NodeID: &lineNode.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(residentBin), "create resident bin")
	testutil.MustNoErr(t, db.SetBinManifest(residentBin.ID, `{"items":[{"catid":"PART-OLD","qty":0}]}`, offStyle, 0), "set off-style manifest")
	testutil.MustNoErr(t, db.ConfirmBinManifest(residentBin.ID, ""), "confirm manifest")

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// Evac leg: wait/pickup at the line, dropoff at the supermarket, tagged with
	// the active-style payload (bp.Code), NOT the resident bin's off-style payload.
	// No sibling, so the swap hold does not apply — this isolates the bind.
	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID: "evac-offstyle", PayloadCode: bp.Code, Quantity: 1, ProcessNode: lineNode.Name,
		Steps: []protocol.ComplexOrderStep{
			{Action: protocol.ActionWait, Node: lineNode.Name},
			{Action: protocol.ActionPickup, Node: lineNode.Name},
			{Action: protocol.ActionDropoff, Node: superNode.Name},
		},
	})
	order, err := db.GetOrderByUUID("evac-offstyle")
	testutil.MustNoErr(t, err, "get evac order")

	if derr := d.DispatchPreparedComplex(order); derr != nil {
		t.Fatalf("evac dispatch returned %v — the removal must bind the resident off-style bin, not wedge on a payload mismatch", derr)
	}

	got, err := db.GetBin(residentBin.ID)
	testutil.MustNoErr(t, err, "re-read resident bin")
	if got.ClaimedBy == nil || *got.ClaimedBy != order.ID {
		t.Fatalf("resident off-style bin claimed_by = %v, want evac order %d — the removal must bind by node, payload-agnostic", got.ClaimedBy, order.ID)
	}
	if got.PayloadCode != offStyle {
		t.Fatalf("resident bin payload_code = %q, want %q unchanged — the manifest must not be rewritten to the order's tag", got.PayloadCode, offStyle)
	}
}

// TestFullDepletion_ClearsManifest verifies that when a move order carries
// remaining_uop=0 (fully depleted bin), the manifest is atomically cleared
// and the bin is claimed in a single operation.
func TestFullDepletion_ClearsManifest(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	// Create a line node (process node) and a filled bin there
	processNode := &nodes.Node{Name: "LINE1-CONSUME", Enabled: true}
	db.CreateNode(processNode)

	bin := &bins.Bin{BinTypeID: 1, Label: "BIN-DEP-1", NodeID: &processNode.ID, Status: "staged"}
	db.CreateBin(bin)
	db.SetBinManifest(bin.ID, `{"items":[{"catid":"PART-A","qty":100}]}`, bp.Code, 100)
	db.ConfirmBinManifest(bin.ID, "")

	// Verify bin starts with manifest
	before, _ := db.GetBin(bin.ID)
	if before.PayloadCode == "" {
		t.Fatal("bin should have payload_code before depletion")
	}

	backend := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, backend)

	// Build an envelope with remaining_uop=0 (fully depleted)
	zero := 0
	orderReq := &protocol.OrderRequest{
		OrderUUID:    "uuid-dep-1",
		OrderType:    "move",
		Quantity:     1,
		SourceNode:   processNode.Name,
		DeliveryNode: lineNode.Name,
		PayloadCode:  bp.Code,
		RemainingUOP: &zero,
	}
	body, _ := json.Marshal(orderReq)
	env := testEnvelope()
	env.Payload = body // an order request's payload is the request itself

	d.HandleOrderRequest(env, orderReq)
	// The claim-move to the scanner: the scanner (mirrored) is the single claim
	// point and seeds the manifest clear from the persisted remaining_uop=0.
	dispatchSimpleViaScanner(t, d, db, "uuid-dep-1")

	// Verify bin's manifest is cleared AND bin is claimed
	got, _ := db.GetBin(bin.ID)
	if got.PayloadCode != "" {
		t.Errorf("PayloadCode = %q, want empty (cleared after full depletion)", got.PayloadCode)
	}
	if got.UOPRemaining != 0 {
		t.Errorf("UOPRemaining = %d, want 0", got.UOPRemaining)
	}
	if got.ManifestConfirmed {
		t.Error("ManifestConfirmed should be false after clear")
	}
	if got.ClaimedBy == nil {
		t.Error("bin should be claimed after dispatch")
	}
}

// TestPartialConsumption_SyncsUOP verifies that when a move order carries
// remaining_uop>0 (partially consumed bin), the UOP is synced to the bin
// record while preserving the manifest and payload_code.
func TestPartialConsumption_SyncsUOP(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	processNode := &nodes.Node{Name: "LINE1-PARTIAL", Enabled: true}
	db.CreateNode(processNode)

	bin := &bins.Bin{BinTypeID: 1, Label: "BIN-PRT-1", NodeID: &processNode.ID, Status: "staged"}
	db.CreateBin(bin)
	manifest := `{"items":[{"catid":"PART-A","qty":100}]}`
	db.SetBinManifest(bin.ID, manifest, bp.Code, 100)
	db.ConfirmBinManifest(bin.ID, "")

	backend := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, backend)

	// remaining_uop=42 — partial consumption
	partial := 42
	orderReq := &protocol.OrderRequest{
		OrderUUID:    "uuid-prt-1",
		OrderType:    "move",
		Quantity:     1,
		SourceNode:   processNode.Name,
		DeliveryNode: lineNode.Name,
		PayloadCode:  bp.Code,
		RemainingUOP: &partial,
	}
	body, _ := json.Marshal(orderReq)
	env := testEnvelope()
	env.Payload = body // an order request's payload is the request itself

	d.HandleOrderRequest(env, orderReq)
	// The claim-move to the scanner: intake persists remaining_uop and queues; the
	// scanner (mirrored here) is the single claim point and seeds the manifest sync
	// from it. This is the end-to-end proof the operator's release-correction count
	// survives the claim-move — the differential tests pin fleet route, not the
	// manifest.
	dispatchSimpleViaScanner(t, d, db, "uuid-prt-1")

	got, _ := db.GetBin(bin.ID)

	// UOP should be synced
	if got.UOPRemaining != 42 {
		t.Errorf("UOPRemaining = %d, want 42", got.UOPRemaining)
	}

	// Manifest should be preserved
	if got.PayloadCode != bp.Code {
		t.Errorf("PayloadCode = %q, want %q (preserved)", got.PayloadCode, bp.Code)
	}
	if got.Manifest == nil {
		t.Error("Manifest should be preserved after partial consumption")
	} else {
		// Postgres JSONB normalizes whitespace/key order, so compare decoded values
		var gotJSON, wantJSON any
		json.Unmarshal([]byte(*got.Manifest), &gotJSON)
		json.Unmarshal([]byte(manifest), &wantJSON)
		gotBytes, _ := json.Marshal(gotJSON)
		wantBytes, _ := json.Marshal(wantJSON)
		if string(gotBytes) != string(wantBytes) {
			t.Errorf("Manifest = %s, want %s", *got.Manifest, manifest)
		}
	}

	// Should be claimed
	if got.ClaimedBy == nil {
		t.Error("bin should be claimed after dispatch")
	}
}

// TestConcurrentRetrieveEmpty_BothClaimed_NoOverlap pins that two retrieve_empty
// orders racing for two bins each claim a different one: claim distribution, not
// the ghost-bin TOCTOU (ClearAndClaim's atomic SQL prevents that). The Find→Claim
// pair is non-atomic, so two goroutines can Find the same bin; the test retries
// the remaining candidates when a claim loses the claimed_by guard (the loser
// re-Finds and takes the other empty), so the outcome is deterministic under -race.
func TestConcurrentRetrieveEmpty_BothClaimed_NoOverlap(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, _, _ = testdb.SetupTestData(t, db)

	// Create a payload with bin type compatibility
	bp := &payloads.Payload{Code: "RACE-BP"}
	db.CreatePayload(bp)
	bt, _ := db.GetBinTypeByCode("DEFAULT")
	db.SetPayloadBinTypes(bp.ID, []int64{bt.ID})

	storageNode := &nodes.Node{Name: "RACE-STORAGE", Zone: "A", Enabled: true}
	db.CreateNode(storageNode)

	// Create two empty bins
	bin1 := &bins.Bin{BinTypeID: bt.ID, Label: "RACE-BIN-1", NodeID: &storageNode.ID, Status: "available"}
	db.CreateBin(bin1)
	bin2 := &bins.Bin{BinTypeID: bt.ID, Label: "RACE-BIN-2", NodeID: &storageNode.ID, Status: "available"}
	db.CreateBin(bin2)

	// Two orders that race to claim. A claim is taken inside the hand,
	// so each rests `pending` with its ask open.
	order1 := &orders.Order{EdgeUUID: "race-1", StationUID: "test", OrderType: protocol.OrderTypeRetrieveEmpty, Status: protocol.StatusPending, Quantity: 1, DeliveryNode: "LINE1-IN"}
	testutil.MustNoErr(t, db.CreateOrder(order1), "create order1")
	testdb.SeedAsk(t, db, order1.ID, protocol.StatusPending, "sg-race-1")
	order2 := &orders.Order{EdgeUUID: "race-2", StationUID: "test", OrderType: protocol.OrderTypeRetrieveEmpty, Status: protocol.StatusPending, Quantity: 1, DeliveryNode: "LINE1-IN"}
	testutil.MustNoErr(t, db.CreateOrder(order2), "create order2")
	testdb.SeedAsk(t, db, order2.ID, protocol.StatusPending, "sg-race-2")

	// Race: two goroutines try to find and claim empty bins concurrently
	var wg sync.WaitGroup
	results := make([]int64, 2)
	errors := make([]error, 2)

	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func(idx int) {
			defer wg.Done()
			orderID := order1.ID
			if idx == 1 {
				orderID = order2.ID
			}
			// Retry on a lost claim race, mirroring production's
			// claimFirstAvailable. Bounded so a genuine "no empties left"
			// condition terminates rather than spinning; with two bins and
			// two goroutines each loses at most once before claiming the other.
			for attempt := 0; attempt < 4; attempt++ {
				found, err := db.FindEmptyCompatibleBin(bp.Code, "", 0, bins.EmptyFence{}, reservations.Anyone, domain.Height{})
				if err != nil || found == nil {
					if err != nil {
						errors[idx] = err
					}
					return
				}
				// Acquire the pending reservation the demoted-CAS ClaimBin
				// guard now requires. On a lost race another order already
				// holds the active (unique-per-bin) reservation, so re-Find —
				// the reserved bin is now excluded — and take the next.
				if rerr := reservations.Acquire(db, orderID, orderID, found.ID, "test"); rerr != nil {
					continue
				}
				if cerr := db.ClaimBin(found.ID, orderID); cerr != nil {
					errors[idx] = cerr
					return
				}
				if cerr := reservations.Confirm(db, orderID, found.ID); cerr != nil {
					errors[idx] = cerr
					return
				}
				results[idx] = found.ID
				return
			}
		}(i)
	}
	wg.Wait()

	// Count successful claims
	successCount := 0
	for i := 0; i < 2; i++ {
		if errors[i] == nil && results[i] > 0 {
			successCount++
		}
	}

	// Both should succeed (two empty bins available)
	if successCount != 2 {
		t.Errorf("expected 2 successful claims (2 empty bins), got %d", successCount)
	}

	// Verify each bin is claimed by exactly one order
	got1, _ := db.GetBin(bin1.ID)
	got2, _ := db.GetBin(bin2.ID)
	if got1.ClaimedBy == nil && got2.ClaimedBy == nil {
		t.Error("expected at least one bin to be claimed")
	}
	// They should have different claimants
	if got1.ClaimedBy != nil && got2.ClaimedBy != nil && *got1.ClaimedBy == *got2.ClaimedBy {
		t.Error("both bins claimed by same order — race condition")
	}
}

// ── HandleOrderRelease + RemainingUOP ───────────────────────────────────────
//
// These stage a complex order with a wait step (StatusStaged, the line bin
// claimed by ApplyComplexPlan), then call HandleOrderRelease with various
// RemainingUOP values: BinManifestService.SyncOrClearForReleased's three branches
// plus the wrong-owner failure (a release on an order whose bin was reassigned).

// stageComplexOrderWithLineBin sets up a complex order whose first non-wait
// pickup is at the line node, dispatches it through HandleComplexOrderRequest
// (which claims the line bin), then forces the order into StatusStaged so
// HandleOrderRelease will accept it.
func stageComplexOrderWithLineBin(t *testing.T, db *store.DB, d *Dispatcher, lineNode *nodes.Node, bp *payloads.Payload, orderUUID, binLabel string) (*orders.Order, *bins.Bin) {
	t.Helper()

	// Destination node for the dropoff step (must exist for step resolution).
	destNode := &nodes.Node{Name: "RELEASE-DEST", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(destNode), "create dest node")

	// Filled bin at the line (outgoing partial/empty after consumption).
	bin := &bins.Bin{BinTypeID: 1, Label: binLabel, NodeID: &lineNode.ID, Status: "staged"}
	if err := db.CreateBin(bin); err != nil {
		t.Fatalf("create bin %s: %v", binLabel, err)
	}
	if err := db.SetBinManifest(bin.ID, `{"items":[{"catid":"PART-A","qty":100}]}`, bp.Code, 100); err != nil {
		t.Fatalf("set manifest %s: %v", binLabel, err)
	}
	if err := db.ConfirmBinManifest(bin.ID, ""); err != nil {
		t.Fatalf("confirm manifest %s: %v", binLabel, err)
	}

	env := testEnvelope()
	d.HandleComplexOrderRequest(env, &protocol.ComplexOrderRequest{
		OrderUUID:   orderUUID,
		PayloadCode: bp.Code,
		Quantity:    1,
		Steps: []protocol.ComplexOrderStep{
			{Action: "wait", Node: lineNode.Name},
			{Action: "pickup", Node: lineNode.Name},
			{Action: "dropoff", Node: destNode.Name},
		},
		// nil at creation — release path is what we're testing.
	})

	// HandleComplexOrderRequest creates the order `queued` and the scanner
	// drives the claim through DispatchPreparedComplex; this harness has no
	// scanner, so the test calls DispatchPreparedComplex as the scanner would.
	order, err := db.GetOrderByUUID(orderUUID)
	testutil.MustNoErr(t, err, "get order")
	// IsAcquiring, for the same reason submitComplexAndDispatch uses it: this is
	// standing in for the scanner, and the scanner gates on the set, not a rung.
	if protocol.IsAcquiring(order.Status) {
		testutil.MustNoErr(t, d.DispatchPreparedComplex(order), "dispatch prepared complex")
		order, err = db.GetOrderByUUID(orderUUID)
		testutil.MustNoErr(t, err, "re-get order after dispatch")
	}
	if testdb.OnlyCart(t, order) == nil {
		t.Fatalf("expected order.BinID to be set by ApplyComplexPlan; got nil")
	}
	if *testdb.OnlyCart(t, order) != bin.ID {
		t.Fatalf("expected order to claim bin %d, got %d", bin.ID, *testdb.OnlyCart(t, order))
	}

	// Staged as the fleet's WAITING stages it (the lifecycle's MarkStaged), so
	// HandleOrderRelease accepts the release.
	testutil.MustNoErr(t, d.lifecycle.MarkStaged(order, "fleet", protocol.OrderUpdate{}), "stage the order")
	order, _ = db.GetOrderByUUID(orderUUID)
	return order, bin
}

func TestHandleOrderRelease_RemainingUOPZeroClearsManifest(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	_, bin := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-rel-zero", "BIN-REL-ZERO")

	// NOTHING PULLED disposition → remaining_uop=0 → manifest cleared.
	zero := 0
	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID:    "uuid-rel-zero",
		RemainingUOP: &zero,
	})

	got, _ := db.GetBin(bin.ID)
	if got.PayloadCode != "" {
		t.Errorf("PayloadCode = %q, want empty (cleared on release)", got.PayloadCode)
	}
	if got.UOPRemaining != 0 {
		t.Errorf("UOPRemaining = %d, want 0", got.UOPRemaining)
	}
	if got.ManifestConfirmed {
		t.Error("ManifestConfirmed should be false after release-clear")
	}
	// Claim must remain — release does not unclaim.
	if got.ClaimedBy == nil {
		t.Error("ClaimedBy should be preserved after release-clear")
	}
}

func TestHandleOrderRelease_RemainingUOPPositiveSyncsUOP(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	_, bin := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-rel-pos", "BIN-REL-POS")

	// SEND PARTIAL BACK disposition → remaining_uop=positive → UOP synced,
	// manifest preserved.
	partial := 800
	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID:    "uuid-rel-pos",
		RemainingUOP: &partial,
	})

	got, _ := db.GetBin(bin.ID)
	if got.UOPRemaining != 800 {
		t.Errorf("UOPRemaining = %d, want 800 (synced from release)", got.UOPRemaining)
	}
	if got.PayloadCode != bp.Code {
		t.Errorf("PayloadCode = %q, want %q (preserved)", got.PayloadCode, bp.Code)
	}
	if got.Manifest == nil {
		t.Error("Manifest should be preserved on partial-back release")
	}
	// NOTE: this assertion does not check manifest CONTENT — it would pass
	// even if the manifest still carried the pre-release qty. The strengthened
	// content assertion lives in TestRegression_15_PartialBackReconstructsManifest
	// (uop_regression_test.go), currently t.Skip'd until fix #15 lands.
}

func TestHandleOrderRelease_RemainingUOPNilLeavesManifestAlone(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	_, bin := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-rel-nil", "BIN-REL-NIL")

	before, _ := db.GetBin(bin.ID)

	// Legacy / Order-A path: nil remaining_uop → no manifest action.
	// Preserves pre-Phase-8 behavior: release dispatches without touching
	// the bin's manifest.
	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID: "uuid-rel-nil",
		// RemainingUOP omitted (nil)
	})

	got, _ := db.GetBin(bin.ID)
	if got.PayloadCode != before.PayloadCode {
		t.Errorf("PayloadCode = %q, want %q (untouched on nil release)", got.PayloadCode, before.PayloadCode)
	}
	if got.UOPRemaining != before.UOPRemaining {
		t.Errorf("UOPRemaining = %d, want %d (untouched on nil release)", got.UOPRemaining, before.UOPRemaining)
	}
}

// TestHandleOrderRelease_ACountLandsOnlyOnTheCartAtTheLine: a release's count
// is the line's word about the cart standing at the order's process node, so
// Core applies it to order.BinID only while that bin stands there. A leg that
// fetches a full and sets it on the line lifts nothing there; its bin is the
// incoming full (its first pickup), and a count on its release would empty a
// real full. The leg that lifts the line's cart holds that cart as its bin
// even when it fetches first (recordClaimedBins takes the bin claimed at the
// process node over the first pickup): the single robot's changeover leg.
func TestHandleOrderRelease_ACountLandsOnlyOnTheCartAtTheLine(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		steps func(line, in, stg, out string) []protocol.ComplexOrderStep
		// lineAfter is the line's cart's count after the release (it stands at 9)
		lineAfter int
	}{
		{name: "a supply's bin is the incoming full, away from the line: not counted",
			steps: func(line, in, stg, out string) []protocol.ComplexOrderStep {
				return []protocol.ComplexOrderStep{
					{Action: protocol.ActionPickup, Node: in}, {Action: protocol.ActionDropoff, Node: stg},
					{Action: protocol.ActionWait, Node: stg}, {Action: protocol.ActionPickup, Node: stg},
					{Action: protocol.ActionDropoff, Node: line},
				}
			}, lineAfter: 9},
		{name: "a single robot's leg fetches before it lifts: the line's cart is counted",
			steps: func(line, in, stg, out string) []protocol.ComplexOrderStep {
				return []protocol.ComplexOrderStep{
					{Action: protocol.ActionPickup, Node: in}, {Action: protocol.ActionDropoff, Node: stg},
					{Action: protocol.ActionWait, Node: line}, {Action: protocol.ActionPickup, Node: line},
					{Action: protocol.ActionDropoff, Node: out}, {Action: protocol.ActionPickup, Node: stg},
					{Action: protocol.ActionDropoff, Node: line},
				}
			}, lineAfter: 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			_, lineNode, bp := testdb.SetupTestData(t, db)
			at := map[string]*nodes.Node{}
			for _, n := range []string{"G-IN", "G-STG", "G-OUT"} {
				at[n] = &nodes.Node{Name: n, Enabled: true}
				testutil.MustNoErr(t, db.CreateNode(at[n]), "create "+n)
			}
			cart := func(label string, node *nodes.Node, count int) *bins.Bin {
				b := &bins.Bin{BinTypeID: 1, Label: label, NodeID: &node.ID, Status: "available"}
				testutil.MustNoErr(t, db.CreateBin(b), "create "+label)
				testutil.MustNoErr(t, db.SetBinManifest(b.ID, `{"items":[]}`, bp.Code, count), "manifest "+label)
				testutil.MustNoErr(t, db.ConfirmBinManifest(b.ID, ""), "confirm "+label)
				return b
			}
			lineCart, full := cart("G-LINE-CART", lineNode, 9), cart("G-FULL", at["G-IN"], 40)
			d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
			o := submitComplexAndDispatch(t, d, db, testEnvelope(), &protocol.ComplexOrderRequest{
				OrderUUID: "g-count", PayloadCode: bp.Code, Quantity: 1, ProcessNode: lineNode.Name,
				Steps: c.steps(lineNode.Name, "G-IN", "G-STG", "G-OUT"),
			})
			if len(o.Carts) == 0 {
				t.Fatalf("the order holds no bin after its dispatch (status %s)", o.Status)
			}
			// The fleet set the full down on staging before the wait.
			testutil.MustNoErr(t, db.MoveBinClearingStaging(full.ID, at["G-STG"].ID, true), "the full to staging")
			testutil.MustNoErr(t, d.lifecycle.MarkStaged(o, "fleet", protocol.OrderUpdate{}), "at its wait")
			zero := 0
			d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{OrderUUID: "g-count", RemainingUOP: &zero})

			gotFull, err := db.GetBin(full.ID)
			testutil.MustNoErr(t, err, "the full")
			if gotFull.PayloadCode != bp.Code || gotFull.UOPRemaining != 40 {
				t.Errorf("the incoming full (the order's carts: %v) reads %q at %d after the release, want %q at 40: "+
					"a count names the cart at the line", testdb.CartRowBins(t, db, o.ID), gotFull.PayloadCode, gotFull.UOPRemaining, bp.Code)
			}
			gotLine, err := db.GetBin(lineCart.ID)
			testutil.MustNoErr(t, err, "the line's cart")
			if gotLine.UOPRemaining != c.lineAfter {
				t.Errorf("the line's cart reads %d after the release, want %d", gotLine.UOPRemaining, c.lineAfter)
			}
		})
	}
}

// TestHandleOrderRelease_BinIDNilFallbackClearsManifest pins the source-node
// fallback: with order.BinID nil and a bin at order.SourceNode (the line),
// HandleOrderRelease looks the bin up there and calls
// SyncOrClearForReleasedNoOwner (no claim guard, since the bin is not this
// order's claim), and the manifest clears.
//
// Scar: a two-robot leg's BinID was never populated, so a release skipped the
// sync and the bin landed at its outbound destination still tagged.
func TestHandleOrderRelease_BinIDNilFallbackClearsManifest(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	// Bin physically at the line with manifest intact (the OLD bin
	// the line consumed down to zero — Edge knows it's empty, Core
	// still has the loaded state because there's no cycle telemetry).
	bin := &bins.Bin{BinTypeID: 1, Label: "BIN-FALLBACK", NodeID: &lineNode.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
	testutil.MustNoErr(t, db.SetBinManifest(bin.ID, `{"items":[{"catid":"PART-A","qty":100}]}`, bp.Code, 100), "set manifest")

	// Order whose BinID is nil but whose SourceNode points at the line.
	// Mimics the production failure mode where ApplyComplexPlan didn't
	// claim a bin for the order at creation time.
	order := &orders.Order{
		EdgeUUID:     "uuid-fallback-clear",
		StationUID:   "line-1",
		OrderType:    OrderTypeComplex,
		Status:       StatusStaged,
		Quantity:     1,
		SourceNode:   lineNode.Name,
		DeliveryNode: "OUTBOUND-DEST",
		PayloadCode:  bp.Code,
		StepsJSON:    `[{"action":"wait","node":"` + lineNode.Name + `"},{"action":"pickup","node":"` + lineNode.Name + `"},{"action":"dropoff","node":"OUTBOUND-DEST"}]`,
		// BinID intentionally nil
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order") // born staged: CreateOrder writes the status given

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// Operator release with NOTHING PULLED → remaining_uop=0.
	zero := 0
	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID:    "uuid-fallback-clear",
		RemainingUOP: &zero,
	})

	got, _ := db.GetBin(bin.ID)
	if got.PayloadCode != "" {
		t.Errorf("PayloadCode = %q, want empty (cleared via source-node fallback)", got.PayloadCode)
	}
	if got.UOPRemaining != 0 {
		t.Errorf("UOPRemaining = %d, want 0 (cleared via fallback)", got.UOPRemaining)
	}
	// The bin was NOT claimed by this order — the no-owner variant
	// should leave claimed_by alone (it was nil, stays nil).
	if got.ClaimedBy != nil {
		t.Errorf("ClaimedBy = %v, want nil (fallback should not claim)", got.ClaimedBy)
	}
}

// TestDispatchPreparedComplex_QueuesOnFullConcreteStorageDropoff pins that a
// complex changeover drop/evac whose final dropoff is a full concrete storage slot
// (a child of a LANE or NGRP, as the fixture builds) queues rather than
// dispatching into the occupied slot. A staging node is a station with no parent,
// outside the storage rule (storageDropoffOf): it is covered by declaration
// (ExclusiveSlot), and TestDeclaredStagingOccupiedByABinQueues is its counterpart.
func TestDispatchPreparedComplex_QueuesOnFullConcreteStorageDropoff(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	// Concrete storage slot under an NGRP, occupied → CheckDropoffCapacity blocks.
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP node type")
	grp := &nodes.Node{Name: "DROP-NGRP", Enabled: true, IsSynthetic: true, NodeTypeID: &grpType.ID}
	testutil.MustNoErr(t, db.CreateNode(grp), "create NGRP")
	slot := &nodes.Node{Name: "DROP-NGRP-S1", Enabled: true, ParentID: &grp.ID}
	testutil.MustNoErr(t, db.CreateNode(slot), "create storage slot")
	occupant := &bins.Bin{BinTypeID: 1, Label: "DROP-OCCUPANT", NodeID: &slot.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(occupant), "occupy slot")

	order := &orders.Order{
		EdgeUUID:     "uuid-drop-full",
		StationUID:   "line-1",
		OrderType:    OrderTypeComplex,
		Status:       StatusQueued,
		Quantity:     1,
		SourceNode:   lineNode.Name,
		DeliveryNode: slot.Name,
		PayloadCode:  bp.Code,
		StepsJSON: `[{"action":"wait","node":"` + lineNode.Name + `"},` +
			`{"action":"pickup","node":"` + lineNode.Name + `"},` +
			`{"action":"dropoff","node":"` + slot.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	// Born `queued` (the birth row is exempt from the cause sweep); a second
	// cause-less `→ queued` row is a write the ladder refuses.
	order, _ = db.GetOrder(order.ID)

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	if err := d.DispatchPreparedComplex(order); err == nil {
		t.Fatal("expected a queue (non-nil error) on a full concrete storage dropoff, got nil (dispatched)")
	}

	got, _ := db.GetOrder(order.ID)
	if got.Status != StatusQueued {
		t.Errorf("status = %q, want queued — a full storage dropoff must not dispatch", got.Status)
	}
	if got.QueueReason == "" {
		t.Errorf("queue_reason empty, want a dropoff-capacity reason")
	}
	if got.VendorOrderID != "" {
		t.Errorf("VendorOrderID = %q, want empty (not dispatched)", got.VendorOrderID)
	}
}

// TestStorageDropoff_RoleGate pins the role classifier that scopes the storage
// capacity gate. A LINE / production dropoff classifies false so a supply leg is
// not capacity-gated (a sibling evac clears the line, which Core cannot model);
// NGRP roots classify false (step re-resolution handles them first); a standalone
// STOR node is storage for the complex family as for the plain path.
func TestStorageDropoff_RoleGate(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storage, lineNode, _ := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP node type")
	grp := &nodes.Node{Name: "CLS-NGRP", Enabled: true, IsSynthetic: true, NodeTypeID: &grpType.ID}
	testutil.MustNoErr(t, db.CreateNode(grp), "create NGRP")
	slot := &nodes.Node{Name: "CLS-NGRP-S1", Enabled: true, ParentID: &grp.ID}
	testutil.MustNoErr(t, db.CreateNode(slot), "create slot")

	cases := []struct {
		name string
		node string
		want bool
	}{
		{"concrete storage slot (child of NGRP)", slot.Name, true},
		{"standalone STOR node", storage.Name, true},
		{"line/production node — two-robot guard", lineNode.Name, false},
		{"synthetic NGRP root — handled by re-resolution", grp.Name, false},
		{"empty", "", false},
		{"missing node", "NO-SUCH-NODE", false},
	}
	for _, c := range cases {
		if got, err := isStorageDropoff(d.db, c.node); got != c.want || err != nil {
			t.Errorf("%s: isStorageDropoff(%q) = %v, %v, want %v", c.name, c.node, got, err, c.want)
		}
	}
}

// TestHandleOrderRelease_BinIDNilFallbackPrefersClaim pins that the fallback
// prefers a claim-based lookup (claimed_by = order.ID) over the node-based one: a
// claimed bin in transit sits at _TRANSIT, not the source node, so a node-only
// fallback misses it. The order has BinID nil and a bin it claims at a node other
// than its source node, which the fallback must find by claim.
func TestHandleOrderRelease_BinIDNilFallbackPrefersClaim(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	// Set up a "transit" node so the bin can sit somewhere other than
	// the line. Doesn't have to be the synthetic _TRANSIT — any non-
	// source node proves the claim-first lookup works regardless of
	// where the bin physically is.
	transitNode := &nodes.Node{Name: "TRANSIT-TEST", IsSynthetic: true, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(transitNode), "create transit node")

	bin := &bins.Bin{BinTypeID: 1, Label: "BIN-CLAIM-FB", NodeID: &transitNode.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
	testutil.MustNoErr(t, db.SetBinManifest(bin.ID, `{"items":[{"catid":"PART-A","qty":50}]}`, bp.Code, 50), "set manifest")

	// Order with BinID=nil but the bin IS claimed by this order. Mimics
	// the DB-write race where ClaimForDispatch took but UpdateOrderBinID
	// failed, OR the transit-state scenario where a complex order's
	// bin has moved to _TRANSIT mid-flight before the operator's release.
	order := &orders.Order{
		EdgeUUID:     "uuid-claim-fb",
		StationUID:   "line-1",
		OrderType:    OrderTypeComplex,
		Status:       StatusStaged,
		Quantity:     1,
		SourceNode:   lineNode.Name,
		ProcessNode:  lineNode.Name,
		DeliveryNode: "OUTBOUND-DEST",
		PayloadCode:  bp.Code,
		StepsJSON:    `[{"action":"wait","node":"` + lineNode.Name + `"},{"action":"pickup","node":"` + lineNode.Name + `"},{"action":"dropoff","node":"OUTBOUND-DEST"}]`,
		// BinID intentionally nil — fallback path will fire.
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order") // born staged: CreateOrder writes the status given
	// Set the claim AFTER the order exists so claimed_by points at a real ID.
	if _, err := db.Exec(`UPDATE bins SET claimed_by=$1 WHERE id=$2`, order.ID, bin.ID); err != nil {
		t.Fatalf("set claimed_by: %v", err)
	}

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	zero := 0
	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID:    "uuid-claim-fb",
		RemainingUOP: &zero,
	})

	got, _ := db.GetBin(bin.ID)
	if got.PayloadCode != "" {
		t.Errorf("PayloadCode = %q, want empty — claim-first fallback should have cleared the manifest of the in-transit claimed bin (node-only lookup at sourceNode would have missed it because the bin is at TRANSIT-TEST, not the line)", got.PayloadCode)
	}
	if got.UOPRemaining != 0 {
		t.Errorf("UOPRemaining = %d, want 0 (cleared via claim-first fallback)", got.UOPRemaining)
	}
}

// TestHandleOrderRelease_BinIDNilFallbackSyncsPartial verifies the
// fallback path for SEND PARTIAL BACK (positive remaining_uop).
func TestHandleOrderRelease_BinIDNilFallbackSyncsPartial(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	bin := &bins.Bin{BinTypeID: 1, Label: "BIN-FALLBACK-PART", NodeID: &lineNode.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
	manifest := `{"items":[{"catid":"PART-A","qty":100}]}`
	testutil.MustNoErr(t, db.SetBinManifest(bin.ID, manifest, bp.Code, 100), "set manifest")

	order := &orders.Order{
		EdgeUUID:     "uuid-fallback-partial",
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
		OrderUUID:    "uuid-fallback-partial",
		RemainingUOP: &partial,
	})

	got, _ := db.GetBin(bin.ID)
	if got.UOPRemaining != 37 {
		t.Errorf("UOPRemaining = %d, want 37 (synced via fallback)", got.UOPRemaining)
	}
	if got.PayloadCode != bp.Code {
		t.Errorf("PayloadCode = %q, want %q (preserved on partial-back)", got.PayloadCode, bp.Code)
	}
	// NOTE: see TestRegression_15_PartialBackFallbackReconstructsManifest
	// (uop_regression_test.go) for the strengthened content assertion that
	// fails on current code and passes once #15 lands.
}

// TestHandleOrderRelease_InTransitWithNoMoreSegmentsIsNoOp pins that a release of
// an in_transit order whose only wait was consumed is a no-op success: the Edge's
// two-robot consolidated release (ReleaseStagedOrders) fans out to both legs of a
// swap, and one is routinely in_transit when the operator clicks. No error reply,
// no fleet block append (splitSegment returns nil past the final wait).
//
// Scar: at Springfield the duplicate was rejected as invalid_state, surfaced on the
// HMI as "order must be staged to release", and forced the operator to fail one.
func TestHandleOrderRelease_InTransitWithNoMoreSegmentsIsNoOp(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	order, _ := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-in-transit-noop", "BIN-IN-TRANSIT-NOOP")

	// Simulate the prior release having already happened: order.Status is
	// in_transit (the lifecycle's Release) and WaitIndex has advanced past the
	// only wait.
	testutil.MustNoErr(t, d.lifecycle.Release(order, "test"), "the prior release")
	testutil.MustNoErr(t, db.UpdateOrderWaitIndex(order.ID, 0, 1), "advance wait_index")

	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID: "uuid-in-transit-noop",
		// RemainingUOP nil — Order A path in the consolidated fan-out.
	})

	msgs, err := db.ListPendingOutbox(10)
	testutil.MustNoErr(t, err, "list outbox")
	for _, m := range msgs {
		if m.MsgType == string(protocol.TypeOrderError) {
			t.Errorf("unexpected error reply enqueued: %s", string(m.Payload))
		}
	}

	// WaitIndex must not advance further — there's nothing to dispatch.
	got, _ := db.GetOrder(order.ID)
	if got.WaitIndex != 1 {
		t.Errorf("WaitIndex = %d, want 1 (no-op should not advance past final wait)", got.WaitIndex)
	}
	if got.Status != StatusInTransit {
		t.Errorf("Status = %q, want in_transit (no-op should not change status)", got.Status)
	}
}

// TestHandleOrderRelease_FaultedLegIsNoOp pins that a release fanned out to a
// bumper-faulted delivery leg (SEER FAILED → Core's non-terminal `faulted`) gets
// no invalid_state reply: the Edge turns any order error but manifest_sync_failed
// into a terminal StatusFailed, killing its mirror while Core's order recovers. No
// error reply, status untouched, nothing dispatched.
func TestHandleOrderRelease_FaultedLegIsNoOp(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	order, _ := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-faulted-noop", "BIN-FAULTED-NOOP")

	// Simulate the delivery robot bumper-faulting mid-drop: SEER FAILED → Core
	// `faulted` (recoverable), as rds/poller maps it, through the lifecycle's
	// MarkFaulted as the vendor-status arm calls it.
	testutil.MustNoErr(t, d.lifecycle.MarkFaulted(order, "", protocol.TermRef{}, "robot bumper-faulted mid-drop", protocol.OrderUpdate{}), "fault the order")
	before, _ := db.GetOrder(order.ID)

	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID: "uuid-faulted-noop",
	})

	msgs, err := db.ListPendingOutbox(10)
	testutil.MustNoErr(t, err, "list outbox")
	for _, m := range msgs {
		if m.MsgType == string(protocol.TypeOrderError) {
			t.Errorf("faulted leg must not enqueue an order-error (Edge would terminally fail the mirror): %s", string(m.Payload))
		}
	}

	// Pure no-op: status stays faulted, wait index untouched.
	got, _ := db.GetOrder(order.ID)
	if got.Status != StatusFaulted {
		t.Errorf("Status = %q, want faulted (no-op must not change status)", got.Status)
	}
	if got.WaitIndex != before.WaitIndex {
		t.Errorf("WaitIndex changed %d -> %d; faulted release must be a pure no-op", before.WaitIndex, got.WaitIndex)
	}
}

// TestHandleOrderRelease_InTransitPastAStationWaitIsANoOp pins that an in_transit
// order whose first (station) wait was released, with a wait still ahead, takes a
// release as a repeat of the one that sent it: appending the segment after the
// wait ahead would carry the robot through a wait nobody released. Nothing
// appended, WaitIndex unchanged, no error reply.
func TestHandleOrderRelease_InTransitPastAStationWaitIsANoOp(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	destNode := &nodes.Node{Name: "MULTI-WAIT-DEST", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(destNode), "create dest node")

	// Two-wait choreography: wait → pickup → wait → dropoff. WaitIndex=1
	// means the first wait was already consumed and the robot is on its way
	// to the second.
	order := &orders.Order{
		EdgeUUID:     "uuid-multi-wait",
		StationUID:   "line-1",
		OrderType:    OrderTypeComplex,
		Status:       StatusInTransit,
		Quantity:     1,
		SourceNode:   lineNode.Name,
		DeliveryNode: destNode.Name,
		PayloadCode:  bp.Code,
		StepsJSON: `[{"action":"wait","node":"` + lineNode.Name + `"},` +
			`{"action":"pickup","node":"` + lineNode.Name + `"},` +
			`{"action":"wait"},` +
			`{"action":"dropoff","node":"` + destNode.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	testutil.MustNoErr(t, db.UpdateOrderVendor(order.ID, "vendor-multi-wait", "DISPATCHED", ""), "set vendor")
	testutil.MustNoErr(t, db.UpdateOrderWaitIndex(order.ID, 0, 1), "set wait_index")

	backend := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, backend)

	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{
		OrderUUID: "uuid-multi-wait",
	})

	msgs, err := db.ListPendingOutbox(10)
	testutil.MustNoErr(t, err, "list outbox")
	for _, m := range msgs {
		if m.MsgType == string(protocol.TypeOrderError) {
			t.Errorf("unexpected error reply enqueued: %s", string(m.Payload))
		}
	}

	got, _ := db.GetOrder(order.ID)
	if got.WaitIndex != 1 {
		t.Errorf("WaitIndex = %d, want 1 (a repeat release past a station wait must not advance)", got.WaitIndex)
	}
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Errorf("fleet appends = %d, want 0", n)
	}
}

// TestDispatchPreparedComplex_NoSourceBinSkipsNotFails pins the new
// architecture: a complex order whose every pickup node is empty (the
// "bin was removed externally before dispatch" condition) lands in
// terminal StatusSkipped via SkipOrderAtomic, NOT StatusFailed via
// FailOrderAtomic. The semantic difference matters operationally —
// Skipped feeds the changeover-task auto-advance path on Edge instead
// of surfacing a sticky red error to the operator.
func TestDispatchPreparedComplex_NoSourceBinSkipsNotFails(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	// Source and destination nodes exist; source has NO bin (the bin was
	// pulled to quality hold before this dispatch tick).
	sourceNode := &nodes.Node{Name: "ALN-EMPTY-1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(sourceNode), "create source node")
	destNode := &nodes.Node{Name: "SMN-OUT-1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(destNode), "create dest node")

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// Stage a complex evac order at the empty source. Shape matches the
	// changeover_planner.go BuildStagedReleaseSteps output: wait → pickup
	// → dropoff. lineNode here stands in for the unused but required
	// "process node" tracking context.
	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID:   "uuid-evac-empty",
		PayloadCode: bp.Code,
		Quantity:    1,
		ProcessNode: sourceNode.Name,
		Steps: []protocol.ComplexOrderStep{
			{Action: "wait", Node: sourceNode.Name},
			{Action: "pickup", Node: sourceNode.Name},
			{Action: "dropoff", Node: destNode.Name},
		},
	})
	_ = lineNode

	order, err := db.GetOrderByUUID("uuid-evac-empty")
	testutil.MustNoErr(t, err, "get order")
	// Born `pending`, like every order.
	if order.Status != StatusPending {
		t.Fatalf("pre-dispatch status = %q, want %q", order.Status, StatusPending)
	}

	// Now drive the dispatcher. Source is empty → no_source_bin → Skip.
	_ = d.DispatchPreparedComplex(order)

	got, err := db.GetOrderByUUID("uuid-evac-empty")
	testutil.MustNoErr(t, err, "re-get order")
	if got.Status != StatusSkipped {
		t.Errorf("status = %q, want %q (no_source_bin must route to Skip, not Fail)", got.Status, StatusSkipped)
	}
	if got.ErrorDetail == "" {
		t.Error("ErrorDetail should be populated with the planning-error detail")
	}
}

// TestDispatchPreparedComplex_BinClaimedElsewhereHolds complements the test
// above: when a bin IS at the source but claimed by another order, the
// order neither Skips nor Fails — it holds `pending` for the retry, because
// the contested bin frees when the other order completes. Pins the gate so
// a future refactor can't accidentally collapse the two cases.
func TestDispatchPreparedComplex_BinClaimedElsewhereHolds(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, _, bp := testdb.SetupTestData(t, db)

	sourceNode := &nodes.Node{Name: "ALN-CLAIMED-1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(sourceNode), "create source node")
	destNode := &nodes.Node{Name: "SMN-OUT-2", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(destNode), "create dest node")

	// Bin at source, but claimed by a different order (id=999 — doesn't
	// matter that the row doesn't exist; the dispatcher only looks at the
	// claim_by pointer for the unavailability check).
	bin := &bins.Bin{BinTypeID: 1, Label: "BIN-CLAIMED-1", NodeID: &sourceNode.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
	testutil.MustNoErr(t, db.SetBinManifest(bin.ID, `{"items":[{"catid":"PART-A","qty":50}]}`, bp.Code, 50), "set manifest")
	testutil.MustNoErr(t, db.ConfirmBinManifest(bin.ID, ""), "confirm manifest")
	bogusOrderID := int64(999999)
	if _, err := db.DB.Exec(`UPDATE bins SET claimed_by=$1 WHERE id=$2`, bogusOrderID, bin.ID); err != nil {
		t.Fatalf("set claimed_by: %v", err)
	}

	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID:   "uuid-evac-claimed",
		PayloadCode: bp.Code,
		Quantity:    1,
		ProcessNode: sourceNode.Name,
		Steps: []protocol.ComplexOrderStep{
			{Action: "wait", Node: sourceNode.Name},
			{Action: "pickup", Node: sourceNode.Name},
			{Action: "dropoff", Node: destNode.Name},
		},
	})

	order, _ := db.GetOrderByUUID("uuid-evac-claimed")
	_ = d.DispatchPreparedComplex(order)

	// A bin present but claimed by another order holds the order acquiring
	// (`pending` here, with no scanner to park it) and the scanner retries,
	// since the bin frees when the other order completes; a dead claimer (the
	// bogus 999999 here) is cleared by the orphan-claim reaper.
	got, _ := db.GetOrderByUUID("uuid-evac-claimed")
	if got.Status != StatusPending {
		t.Errorf("status = %q, want %q (bin present but claimed elsewhere now HOLDS for retry, not Fail)", got.Status, StatusPending)
	}
}

// TestHandleOrderRelease_AnOldStreamStationsReleaseTakesTodaysPath: a release
// that names no row of a station log, as every Edge before the log sends it,
// is applied as before the log. With no AsOf it ends the line cart's
// generation at the release; with an AsOf for the cart's generation it is
// fenced at the stream and bumps nothing. Either way the cart, at the line at
// 100, is written at the 40 declared.
func TestHandleOrderRelease_AnOldStreamStationsReleaseTakesTodaysPath(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		asOf  bool
		bumps int64
	}{
		{name: "no AsOf: the generation ends at the release", bumps: 1},
		{name: "an AsOf: fenced at the stream, no bump", asOf: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := testDB(t)
			_, lineNode, bp := testdb.SetupTestData(t, db)
			d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
			_, bin := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-old-stream", "BIN-OLD-STREAM")
			before, err := db.GetBin(bin.ID)
			testutil.MustNoErr(t, err, "the line cart before the release")
			n := 40
			rel := &protocol.OrderRelease{OrderUUID: "uuid-old-stream", RemainingUOP: &n,
				Disposition: &protocol.UOPDisposition{Kind: protocol.DispositionReleasePartial, Count: n}}
			if c.asOf {
				rel.AsOf = &protocol.ReleaseFence{BinID: bin.ID, Epoch: before.DeltaEpoch}
			}
			d.HandleOrderRelease(testEnvelope(), rel)
			got, err := db.GetBin(bin.ID)
			testutil.MustNoErr(t, err, "the line cart after the release")
			if got.DeltaEpoch != before.DeltaEpoch+c.bumps || got.UOPRemaining != n {
				t.Errorf("the line cart reads %d at epoch %d after the release, want %d at epoch %d",
					got.UOPRemaining, got.DeltaEpoch, n, before.DeltaEpoch+c.bumps)
			}
		})
	}
}

// TestHandleOrderRelease_ALogStationsReleaseWithNoAsOfIsAppliedAtItsRow: a
// release from a station on the log sends no AsOf and names its RELEASE's
// row, row 3 of era 1. Its count of 10 is declared at that row under the
// sender, the line cart (at the line at 100) is written at 10, and its
// generation stays.
func TestHandleOrderRelease_ALogStationsReleaseWithNoAsOfIsAppliedAtItsRow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	_, bin := stageComplexOrderWithLineBin(t, db, d, lineNode, bp, "uuid-log-row", "BIN-LOG-ROW")
	before, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "the line cart before the release")
	env, n := testEnvelope(), 10
	d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: "uuid-log-row", RemainingUOP: &n,
		Disposition: &protocol.UOPDisposition{Kind: protocol.DispositionReleasePartial, Count: n, LogEra: 1, LogID: 3}})
	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "the line cart after the release")
	if got.DeltaEpoch != before.DeltaEpoch || got.UOPRemaining != n {
		t.Errorf("the line cart reads %d at epoch %d after the release, want %d at epoch %d: "+
			"a release at its log row ends no generation", got.UOPRemaining, got.DeltaEpoch, n, before.DeltaEpoch)
	}
	f, err := stationlog.Fold(db.DB, bin.ID)
	testutil.MustNoErr(t, err, "fold the line cart")
	if !f.Declared || f.Count != n || f.From.Station != env.Src.Station || f.From.Era != 1 || f.From.Anchor != 3 || !f.From.Edge {
		t.Errorf("the line cart folds to %+v, want %d declared at %s's row 3 of era 1", f, n, env.Src.Station)
	}
}

// materialMove sends the Material page's move of a cart at 100 off a line
// (name), with a count of 42 written as row id of era era of the sender's log
// (no row for era 0), and runs it to its claim as the scanner does: the find,
// the soft hold, then the hand (DispatchHand), whose claim is takeHandTx's. It
// answers the dispatcher, the cart as it stood before the move, the envelope
// and the request.
func materialMove(t *testing.T, db *store.DB, name string, era, id int64) (*Dispatcher, *bins.Bin, *protocol.Envelope, *protocol.OrderRequest) {
	t.Helper()
	_, lineNode, bp := testdb.SetupTestData(t, db)
	line := &nodes.Node{Name: name + "-LINE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(line), "the line")
	cart := &bins.Bin{BinTypeID: 1, Label: name + "-CART", NodeID: &line.ID, Status: "staged"}
	testutil.MustNoErr(t, db.CreateBin(cart), "the cart")
	testutil.MustNoErr(t, db.SetBinManifest(cart.ID, `{"items":[{"catid":"PART-A","qty":100}]}`, bp.Code, 100), "fill it")
	testutil.MustNoErr(t, db.ConfirmBinManifest(cart.ID, ""), "confirm it")
	before, err := db.GetBin(cart.ID)
	testutil.MustNoErr(t, err, "the cart before the move")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	n := 42
	req := &protocol.OrderRequest{OrderUUID: "uuid-" + name, OrderType: OrderTypeMove, Quantity: 1,
		SourceNode: line.Name, DeliveryNode: lineNode.Name, PayloadCode: bp.Code, RemainingUOP: &n, LogEra: era, LogID: id}
	body, err := json.Marshal(req)
	testutil.MustNoErr(t, err, "the request")
	env := testEnvelope()
	env.Payload = body // an order request's payload is the request itself
	d.HandleOrderRequest(env, req)
	o, err := db.GetOrderByUUID(req.OrderUUID)
	testutil.MustNoErr(t, err, "the move")
	found := d.planner.finder.FindSource(o, IntentFull)
	if found.Outcome != OutcomeFound || found.Bin.ID != cart.ID {
		t.Fatalf("the move's find: %+v, want the cart %d", found, cart.ID)
	}
	testutil.MustNoErr(t, d.binManifest.ReserveForDispatch(cart.ID, o.ID), "soft-hold the cart")
	testdb.HoldCart(t, db, o.ID, cart.ID)
	o, err = db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "the move after its soft hold")
	_, err = d.DispatchHand(o, cart.ID, found.Node, lineNode)
	testutil.MustNoErr(t, err, "the move's hand")
	return d, before, env, req
}

// TestMaterialMove_AnOlderEdgesCountIsClaimedAsToday: a Material page's move
// whose count names no row of its sender's log (an older Edge's, or a station
// before the log) is claimed as before the row: the cart at 100 is written at
// 42 with a new generation, the count declared at Core; the order keeps no row.
func TestMaterialMove_AnOlderEdgesCountIsClaimedAsToday(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, before, _, req := materialMove(t, db, "MM-OLD", 0, 0)
	got, err := db.GetBin(before.ID)
	testutil.MustNoErr(t, err, "the cart after the claim")
	if got.UOPRemaining != 42 || got.DeltaEpoch == before.DeltaEpoch || got.ClaimedBy == nil {
		t.Errorf("the cart reads %d at epoch %d (was %d), claimed by %v; want 42 under a new generation, claimed",
			got.UOPRemaining, got.DeltaEpoch, before.DeltaEpoch, got.ClaimedBy)
	}
	f, err := stationlog.Fold(db.DB, before.ID)
	testutil.MustNoErr(t, err, "fold the cart")
	if !f.Declared || f.From.Count != 42 || f.From.Edge {
		t.Errorf("the cart folds from %+v, want 42 declared at Core", f.From)
	}
	o, err := db.GetOrderByUUID(req.OrderUUID)
	testutil.MustNoErr(t, err, "the move")
	if at := countRowOf(o); at != nil || o.RemainingUOPLogEra != 0 || o.RemainingUOPLogID != 0 {
		t.Errorf("the move keeps row %d/%d (%+v), want none", o.RemainingUOPLogEra, o.RemainingUOPLogID, at)
	}
}

// TestMaterialMove_TheCountsRowRidesTheOrderToTheClaim: a Material page's move
// whose count is row 3 of era 1 of its sender's log keeps that row on the order
// from intake (orders.remaining_uop_log_era, remaining_uop_log_id), where the
// claim, which has no envelope, reads it under the order's station
// (countRowOf). The same request again is a repeat: it moves neither the
// order's row nor the cart, and declares nothing.
func TestMaterialMove_TheCountsRowRidesTheOrderToTheClaim(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	d, before, env, req := materialMove(t, db, "MM-RIDES", 1, 3)
	o, err := db.GetOrderByUUID(req.OrderUUID)
	testutil.MustNoErr(t, err, "the move")
	want := audit.LogAnchor{Station: env.Src.Station, Era: 1, ID: 3}
	if got := countRowOf(o); o.StationUID != env.Src.Station || got == nil || *got != want {
		t.Errorf("the move of %q names row %+v, want %+v", o.StationUID, got, want)
	}
	cart, err := db.GetBin(before.ID)
	testutil.MustNoErr(t, err, "the cart after the claim")
	declared := func() (n int) {
		t.Helper()
		testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM bin_declarations WHERE bin_id = $1`, before.ID).Scan(&n),
			"the cart's declarations")
		return n
	}
	decls := declared()
	d.HandleOrderRequest(env, req)
	again, err := db.GetBin(before.ID)
	testutil.MustNoErr(t, err, "the cart after the repeat")
	o2, err := db.GetOrderByUUID(req.OrderUUID)
	testutil.MustNoErr(t, err, "the move after the repeat")
	if again.UOPRemaining != cart.UOPRemaining || again.DeltaEpoch != cart.DeltaEpoch || declared() != decls ||
		o2.ID != o.ID || o2.RemainingUOPLogEra != 1 || o2.RemainingUOPLogID != 3 {
		t.Errorf("the repeat left the cart at %d, epoch %d, %d declaration(s), and move %d at row %d/%d; want %d, "+
			"epoch %d, %d, move %d at row 1/3", again.UOPRemaining, again.DeltaEpoch, declared(), o2.ID,
			o2.RemainingUOPLogEra, o2.RemainingUOPLogID, cart.UOPRemaining, cart.DeltaEpoch, decls, o.ID)
	}
}

// TestMaterialMove_ALogStationsCountIsClaimedAtItsRow: the Material page's
// move of a cart at 100 with a count of 42 written as row 3 of era 1 of the
// sender's log: the claim declares 42 at that row under the sender, writes the
// cart at 42 and keeps its generation.
func TestMaterialMove_ALogStationsCountIsClaimedAtItsRow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, before, env, _ := materialMove(t, db, "MM-ROW", 1, 3)
	got, err := db.GetBin(before.ID)
	testutil.MustNoErr(t, err, "the cart after the claim")
	if got.UOPRemaining != 42 || got.DeltaEpoch != before.DeltaEpoch {
		t.Errorf("the cart reads %d at epoch %d after the claim, want 42 at epoch %d: "+
			"a count at its log row ends no generation", got.UOPRemaining, got.DeltaEpoch, before.DeltaEpoch)
	}
	f, err := stationlog.Fold(db.DB, before.ID)
	testutil.MustNoErr(t, err, "fold the cart")
	if !f.Declared || f.Count != 42 || f.From.Station != env.Src.Station || f.From.Era != 1 || f.From.Anchor != 3 ||
		!f.From.Edge {
		t.Errorf("the cart folds to %+v, want 42 declared at %s's row 3 of era 1", f, env.Src.Station)
	}
}
