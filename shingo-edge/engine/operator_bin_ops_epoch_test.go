package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
)

// TestRegression_LoadBin_SeedsActiveBinEpochFromCoreResponse: engine.LoadBin
// threads Core's LoadBin DeltaEpoch into the runtime write rather than drop it.
//
// This exercises the fallback (ManualLoad) path — no L1 retrieve_empty is in
// flight — and asserts the epoch reached the inventory-delta sink. Downstream L2
// side-cycle creation is out of scope; ManualLoad is invoked before any L2 work,
// so the assertion doesn't depend on LoadBin's overall return.
//
// Scar: manually-loaded bins landed at epoch 0, so Core rejected their
// BinUOPDelta messages via the epoch-aware dedup guard.
func TestRegression_LoadBin_SeedsActiveBinEpochFromCoreResponse(t *testing.T) {
	t.Parallel()

	const wantEpoch = 7
	// Core stub: POST = LoadBin (returns the delta epoch). LoadBin's occupancy
	// gate reads the bins table: an occupied, empty bin there.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_ = json.NewEncoder(w).Encode(BinLoadResponse{
				Status: "ok", BinID: 42, PayloadCode: "PART-A", UOPRemaining: 100, DeltaEpoch: wantEpoch,
			})
			return
		}
		_ = json.NewEncoder(w).Encode([]protocol.NodeBinInfo{{NodeName: "LOADER", Occupied: true, PayloadCode: ""}})
	}))
	defer srv.Close()

	db := testEngineDB(t)
	_, nodeID, _ := seedLoaderNode(t, db, "SNF2", "LOADER")

	eng := testEngine(t, db)
	seedCoreLoader(t, eng, sharedLoaderInfo("LOADER", "produce", "operator", "PART-A", 0, 0))
	sink := &fakeDeltaSink{db: db}
	eng.SetInventoryDeltaSink(sink)
	bridgeCore(t, eng, srv.URL)
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: "LOADER", Occupied: true, BinID: 42})

	manifest := []protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 100, Description: "x"}}
	err := eng.LoadBin(nodeID, "PART-A", declaredUOP(100), manifest)

	if len(sink.manualLoadCalls) != 1 {
		t.Fatalf("expected exactly 1 ManualLoad call, got %d (LoadBin err=%v)", len(sink.manualLoadCalls), err)
	}
	if got := sink.manualLoadCalls[0].Epoch; got != wantEpoch {
		t.Errorf("ManualLoad epoch = %d, want %d — Core's LoadBin DeltaEpoch must seed active_bin_epoch, not 0", got, wantEpoch)
	}
}

// TestClearBin_TakesTheEpochCoreReturns closes the consume-side clear route.
//
// Clearing a carrier for reuse starts a new life for it on Core: Core bumps the
// version stamp and hands the new one straight back in the reply. The Edge threw
// the whole reply away and kept the old stamp, so from that moment every count it
// reported for that carrier was discarded — the same loss the admin-adjustment
// path had, arriving through a different door.
func TestClearBin_TakesTheEpochCoreReturns(t *testing.T) {
	t.Parallel()

	const clearedBin = int64(4242)
	const boundEpoch, wantEpoch = int64(7), int64(8)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/telemetry/bin-clear" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok", "bin_id": clearedBin, "delta_epoch": wantEpoch,
			})
			return
		}
		// node-bins: the window holds the carrier about to be cleared.
		_ = json.NewEncoder(w).Encode([]map[string]any{{"occupied": true, "payload_code": "PART-CE"}})
	}))
	defer srv.Close()

	db := testEngineDB(t)
	nodeID, _ := seedManualSwapClaim(t, db, "CLR-EPOCH", "consume", "PART-CE", "EMPTY-TOTES")

	eng := testEngine(t, db)
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})
	bridgeCore(t, eng, srv.URL)

	rt, err := db.EnsureProcessNodeRuntime(nodeID)
	if err != nil || rt == nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	bin := clearedBin
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, rt.ActiveClaimID, &bin, boundEpoch, 25), "bind the carrier at its current stamp")

	testutil.MustNoErr(t, eng.ClearBin(nodeID, "", false, nil), "ClearBin")

	rt, err = db.GetProcessNodeRuntime(nodeID)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != wantEpoch {
		t.Errorf("epoch = %d, want %d — Core bumped the stamp on the clear and sent it back "+
			"in the same reply; keeping the old one means every count reported for this "+
			"carrier from here on is discarded", rt.ActiveBinEpoch, wantEpoch)
	}
	if rt.RemainingUOPCached != 0 {
		t.Errorf("remaining = %d, want 0 — the clear still zeroes the count", rt.RemainingUOPCached)
	}
}

// TestClearBin_IgnoresTheEpochWhenADifferentCarrierIsBound guards the direction
// that would corrupt: Core resolves which carrier to clear from its own view of
// the node, so a reply can name a carrier the Edge is not pointing at. Adopting
// that stamp would put one carrier's generation on another's counts.
func TestClearBin_IgnoresTheEpochWhenADifferentCarrierIsBound(t *testing.T) {
	t.Parallel()

	const boundBin, clearedBin = int64(5001), int64(5002)
	const boundEpoch = int64(7)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/telemetry/bin-clear" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok", "bin_id": clearedBin, "delta_epoch": 99,
			})
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"occupied": true, "payload_code": "PART-CE2"}})
	}))
	defer srv.Close()

	db := testEngineDB(t)
	nodeID, _ := seedManualSwapClaim(t, db, "CLR-EPOCH-X", "consume", "PART-CE2", "EMPTY-TOTES")

	eng := testEngine(t, db)
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})
	bridgeCore(t, eng, srv.URL)

	rt, err := db.EnsureProcessNodeRuntime(nodeID)
	if err != nil || rt == nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	bin := boundBin
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, rt.ActiveClaimID, &bin, boundEpoch, 25), "bind a different carrier")

	testutil.MustNoErr(t, eng.ClearBin(nodeID, "", false, nil), "ClearBin")

	rt, err = db.GetProcessNodeRuntime(nodeID)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.ActiveBinEpoch != boundEpoch {
		t.Errorf("epoch = %d, want %d — the reply named carrier %d and this node is holding %d; "+
			"the stamp belongs to a carrier that is not here", rt.ActiveBinEpoch, boundEpoch, clearedBin, boundBin)
	}
}

// TestClearBin_TheZeroLandsOnlyOnTheClearedCarrier: Core clears the carrier
// it sees at the node and names it. When the seat holds another, the CLEAR's
// zero is not that carrier's: the bound carrier keeps its count, and the
// refused write writes nothing else either (the identity stands). Its control
// is TestClearBin_TakesTheEpochCoreReturns, where the named carrier is bound.
func TestClearBin_TheZeroLandsOnlyOnTheClearedCarrier(t *testing.T) {
	t.Parallel()
	const boundBin, clearedBin = int64(5011), int64(5012)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/telemetry/bin-clear" {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "bin_id": clearedBin, "delta_epoch": 99})
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"occupied": true, "payload_code": "PART-CE3"}})
	}))
	defer srv.Close()
	db := testEngineDB(t)
	nodeID, _ := seedManualSwapClaim(t, db, "CLR-ZERO-X", "consume", "PART-CE3", "EMPTY-TOTES")
	eng := testEngine(t, db)
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})
	bridgeCore(t, eng, srv.URL)
	rt, err := db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	bin := boundBin
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, rt.ActiveClaimID, &bin, 7, 25), "bind another carrier")
	before, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the seat")

	testutil.MustNoErr(t, eng.ClearBin(nodeID, "", false, nil), "ClearBin")

	after, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the seat")
	var held int64
	if after.ActiveBinID != nil {
		held = *after.ActiveBinID
	}
	if held != boundBin || after.RemainingUOPCached != 25 {
		t.Errorf("the seat holds bin %d at %d, want %d at 25: the zero was for %d", held, after.RemainingUOPCached, boundBin, clearedBin)
	}
	if after.LinesideSource != before.LinesideSource || after.LinesidePayloadKnown != before.LinesidePayloadKnown {
		t.Errorf("the identity moved from %q (known %t) to %q (known %t): a refused write writes nothing",
			before.LinesideSource, before.LinesidePayloadKnown, after.LinesideSource, after.LinesidePayloadKnown)
	}
}

// declaredUOP is a count somebody took, as LoadBin wants it: a pointer, so
// that "they declared this many" and "nobody declared one" are different
// values rather than the same integer read two ways.
func declaredUOP(n int64) *int64 { return &n }

// loadBinWireProbe stands in for Core on the bin-load call and records the
// request exactly as it arrived, so a test can tell a count that was DECLARED
// ZERO from one that was never declared at all. Decoding into BinLoadRequest is
// what makes that visible: the field is a pointer, so absence is nil and a
// declared zero is a pointer to zero.
type loadBinWireProbe struct {
	got         *BinLoadRequest
	resolvedUOP int
	noBin       bool   // answer as a Core whose LOAD reply names no bin
	during      func() // runs while Core holds the LOAD, before it answers
}

func (p *loadBinWireProbe) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/bin-load"):
			var req BinLoadRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			p.got = &req
			if p.during != nil {
				p.during()
			}
			bin := int64(42)
			if p.noBin {
				bin = 0
			}
			_ = json.NewEncoder(w).Encode(BinLoadResponse{
				Status: "ok", BinID: bin, PayloadCode: "PART-A",
				UOPRemaining: p.resolvedUOP, DeltaEpoch: 1,
			})
		default:
			_ = json.NewEncoder(w).Encode([]protocol.NodeBinInfo{{NodeName: "LOADER", Occupied: true, PayloadCode: ""}})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func loadBinTestEngine(t *testing.T, srv *httptest.Server) (*Engine, *store.DB, int64) {
	t.Helper()
	db := testEngineDB(t)
	_, nodeID, _ := seedLoaderNode(t, db, "SNF2", "LOADER")
	eng := testEngine(t, db)
	seedCoreLoader(t, eng, sharedLoaderInfo("LOADER", "produce", "operator", "PART-A", 0, 0))
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})
	bridgeCore(t, eng, srv.URL)
	// LOAD's occupancy check reads the bins table: an empty carrier there.
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: "LOADER", Occupied: true, BinID: 42})
	return eng, db, nodeID
}

// TestLoadBin_UndeclaredCountTravelsAsAbsence: nobody declared a count, so the
// field is omitted and Core answers from the payload's standard pack.
//
// It also pins that the Edge does NOT look the template up itself. It used to,
// and that was the defect's first half: its manifest lookup reported every
// failure as a nil result, so the lookup produced 0 whenever it did not work,
// and 0 was the same value the wire used for "undeclared" — one number, three
// meanings, and no way back.
func TestLoadBin_UndeclaredCountTravelsAsAbsence(t *testing.T) {
	t.Parallel()

	probe := &loadBinWireProbe{resolvedUOP: 40}
	eng, _, nodeID := loadBinTestEngine(t, probe.server(t))

	_ = eng.LoadBin(nodeID, "PART-A", nil,
		[]protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 250}})

	if probe.got == nil {
		t.Fatal("Core never received a bin-load request")
	}
	if probe.got.UOPCount != nil {
		t.Errorf("uop_count = %d, want it ABSENT — an undeclared count is a question for Core, "+
			"and sending a number makes it indistinguishable from one somebody counted",
			*probe.got.UOPCount)
	}
}

// TestLoadBin_DeclaredCountTravelsAsGiven: the operator counted, so their
// number goes on the wire untouched. This is the operator-authorship rule at
// the wire: a count somebody took is not improved by anything downstream.
func TestLoadBin_DeclaredCountTravelsAsGiven(t *testing.T) {
	t.Parallel()

	probe := &loadBinWireProbe{resolvedUOP: 250}
	eng, _, nodeID := loadBinTestEngine(t, probe.server(t))

	declared := int64(250)
	_ = eng.LoadBin(nodeID, "PART-A", &declared,
		[]protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 250}})

	if probe.got == nil || probe.got.UOPCount == nil {
		t.Fatal("uop_count was absent; the operator declared 250")
	}
	if *probe.got.UOPCount != declared {
		t.Errorf("uop_count = %d, want %d", *probe.got.UOPCount, declared)
	}
}

// TestLoadBin_DeclaredZeroIsRefused: a carrier is loaded with 1 or more, so a
// LOAD declaring 0, or a negative, is refused here, with the sentence Core's
// doors give, and Core is not asked. The refusal stands before the replace branch, so a LOAD
// onto a partial of its part (REPLACE PARTIAL) is refused the same way. The
// sentence is shared/testdata/load-refusals.json's load_of_zero, the one
// spelling Core's and the pages' copies are held to as well.
func TestLoadBin_DeclaredZeroIsRefused(t *testing.T) {
	t.Parallel()
	const file = "shared/testdata/load-refusals.json"
	raw, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(file)))
	testutil.MustNoErr(t, err, "read "+file)
	var f struct {
		LoadOfZero string `json:"load_of_zero"`
	}
	testutil.MustNoErr(t, json.Unmarshal(raw, &f), "parse "+file)
	want := f.LoadOfZero
	if want == "" {
		t.Fatalf("%s has no load_of_zero: nothing was checked", file)
	}
	zero := int64(0)
	t.Run("a bare carrier", func(t *testing.T) {
		t.Parallel()
		probe := &loadBinWireProbe{resolvedUOP: 0}
		eng, _, nodeID := loadBinTestEngine(t, probe.server(t))
		err := eng.LoadBin(nodeID, "PART-A", &zero,
			[]protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 250}})
		if err == nil || err.Error() != want {
			t.Errorf("LoadBin of 0 answered %v, want %q", err, want)
		}
		if probe.got != nil {
			t.Error("Core was asked to load; a LOAD of 0 is refused before it is sent")
		}
	})
	t.Run("a negative, by the same check", func(t *testing.T) {
		t.Parallel()
		probe := &loadBinWireProbe{resolvedUOP: 0}
		eng, _, nodeID := loadBinTestEngine(t, probe.server(t))
		negative := int64(-3)
		err := eng.LoadBin(nodeID, "PART-A", &negative,
			[]protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 250}})
		if err == nil || err.Error() != want {
			t.Errorf("LoadBin of -3 answered %v, want %q: a LOAD's count is 1 or more, one check", err, want)
		}
		if probe.got != nil {
			t.Error("Core was asked to load; a negative LOAD is refused before it is sent")
		}
	})
	t.Run("a partial of its part (the replace)", func(t *testing.T) {
		t.Parallel()
		const window = "SC-RP-ZERO"
		eng, core, nodeID := scHomeEngine(t, window)
		core.setPartial(window, "PART-SC", 30, 100)
		err := eng.LoadBin(nodeID, "", &zero, scManifest)
		if err == nil || err.Error() != want {
			t.Errorf("LoadBin of 0 on a partial answered %v, want %q", err, want)
		}
		if n := len(loadsSent(core)); n != 0 {
			t.Errorf("bin-load requests = %d, want 0: a LOAD of 0 is refused before it is sent", n)
		}
	})
}

// TestLoadBin_SeatsTheCountCoreResolved is the regression pin for the seam
// defect: Core resolves an undeclared count from the standard pack and returns
// what it wrote, and THAT is what the node must be seated with.
//
// Seating the request's own value instead left Core holding a full carrier and
// the Edge holding a starved node, for the same bin, at the same moment — the
// policy-number-in-a-measurement-field shape the capacity seed was deleted for,
// arriving by a different door.
func TestLoadBin_SeatsTheCountCoreResolved(t *testing.T) {
	t.Parallel()

	const coreResolved = 4500
	probe := &loadBinWireProbe{resolvedUOP: coreResolved}
	eng, db, nodeID := loadBinTestEngine(t, probe.server(t))

	// Undeclared: the request carries nothing, so the only count in the system
	// is the one Core sends back.
	_ = eng.LoadBin(nodeID, "PART-A", nil,
		[]protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 250}})

	rt, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil || rt == nil {
		t.Fatalf("read runtime: %v", err)
	}
	if rt.RemainingUOPCached != coreResolved {
		t.Errorf("remaining = %d, want %d — Core resolved and wrote %d for this bin; "+
			"seating anything else puts the Edge and the ledger into disagreement about "+
			"a carrier both of them can see", rt.RemainingUOPCached, coreResolved, coreResolved)
	}
}

// TestLoadBin_ALoadNamingNoBinWritesOnlyOverTheCartTheTapRead: a LOAD whose
// answer names no bin (a Core that predates the field) writes Core's count
// onto the seat with no cart. That write is for the seat as the tap read it,
// here empty: a cart that lands while Core holds the LOAD (B, bin 4402 at 40)
// keeps its seat and count. The control row has nothing land, and the empty
// seat takes Core's count.
func TestLoadBin_ALoadNamingNoBinWritesOnlyOverTheCartTheTapRead(t *testing.T) {
	t.Parallel()
	const b = int64(4402)
	for _, c := range []struct {
		name      string
		land      bool
		wantBin   int64 // 0: none
		wantCount int
	}{
		{name: "control: nothing landed", wantCount: 4500},
		{name: "B landed while Core held the LOAD", land: true, wantBin: b, wantCount: 40},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			probe := &loadBinWireProbe{resolvedUOP: 4500, noBin: true}
			eng, db, nodeID := loadBinTestEngine(t, probe.server(t))
			if c.land {
				probe.during = func() {
					bin := b
					if err := db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, &bin, 1, 40); err != nil {
						t.Errorf("B lands: %v", err)
					}
				}
			}
			_ = eng.LoadBin(nodeID, "PART-A", nil, []protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 250}})
			rt, err := db.GetProcessNodeRuntime(nodeID)
			if err != nil || rt == nil {
				t.Fatalf("read runtime: %v", err)
			}
			var bin int64
			if rt.ActiveBinID != nil {
				bin = *rt.ActiveBinID
			}
			if bin != c.wantBin || rt.RemainingUOPCached != c.wantCount {
				t.Errorf("the seat holds bin %d at %d, want bin %d (0: none) at %d", bin, rt.RemainingUOPCached, c.wantBin, c.wantCount)
			}
		})
	}
}

// TestLoadBin_TheEmptysReceiptGoesAheadOfTheAsk: the LOAD tap is the receipt of
// the delivered empty, and it is on its way before Core is asked to load: Core
// hears it first, and hears it when the station never learns the LOAD's answer.
// A LOAD Core refuses has received the empty all the same, which stands there.
//
// Scar: the receipt waited for the LOAD's answer. A station restarted in
// between never sent it, and the window's next empty was refused as one
// already owed until Core's sweep received the first.
func TestLoadBin_TheEmptysReceiptGoesAheadOfTheAsk(t *testing.T) {
	t.Parallel()
	probe := &loadBinWireProbe{resolvedUOP: 40}
	eng, db, nodeID := loadBinTestEngine(t, probe.server(t))
	l1 := scDeliveredRetrieve(t, db, "l1-receipt-first", protocol.OrderTypeRetrieveEmpty, nodeID, true, "LOADER")
	received := func() string {
		o, err := db.GetOrder(l1)
		msgs, oerr := db.ListPendingOutbox(100)
		if err != nil || oerr != nil {
			return fmt.Sprintf("%v, %v", err, oerr)
		}
		n := 0
		for _, m := range msgs {
			if m.MsgType == protocol.TypeOrderReceipt {
				n++
			}
		}
		return fmt.Sprintf("%s, receipts queued %d", o.Status, n)
	}
	var atTheAsk string
	probe.during = func() { atTheAsk = received() }
	_ = eng.LoadBin(nodeID, "PART-A", nil, []protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 250}})
	const want = "confirmed, receipts queued 1"
	if atTheAsk != want {
		t.Errorf("the empty's order while Core holds the LOAD: %s; want %s", atTheAsk, want)
	}
	if after := received(); after != want {
		t.Errorf("the empty's order after the LOAD: %s; want %s", after, want)
	}
}

// TestLoadBin_ARefusedLoadRecordsNoIdentity: what the loaded cart is (the
// operator's part) is recorded only with the seat write it describes. The LOAD
// answer names no bin, so its write is for the seat as the tap read it, empty;
// a cart landing while Core holds the LOAD (bin 4402, recorded as PART-B by its
// landing) refuses it, and the seat still says PART-B from the landing. The
// control rows have nothing land, and the seat says PART-A from the operator.
// The failedL1 rows add a delivered L1 whose confirm fails (a statement that
// aborts), so the LOAD's early record precedes the same hand load.
func TestLoadBin_ARefusedLoadRecordsNoIdentity(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		land       bool
		failedL1   bool
		wantPart   domain.LinesidePayloadCode
		wantSource domain.CarrierSource
	}{
		{name: "control: nothing landed", wantPart: "PART-A", wantSource: domain.CarrierFromOperator},
		{name: "B landed while Core held the LOAD", land: true, wantPart: "PART-B", wantSource: domain.CarrierFromLanding},
		{name: "control: the L1's confirm failed, nothing landed", failedL1: true, wantPart: "PART-A", wantSource: domain.CarrierFromOperator},
		{name: "the L1's confirm failed, B landed while Core held the LOAD", land: true, failedL1: true,
			wantPart: "PART-B", wantSource: domain.CarrierFromLanding},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			probe := &loadBinWireProbe{resolvedUOP: 4500, noBin: true}
			eng, db, nodeID := loadBinTestEngine(t, probe.server(t))
			if c.failedL1 {
				l1, err := db.CreateOrder("l1-confirm-fails", protocol.OrderTypeRetrieve, &nodeID, true, 1, "LOADER", "", "", protocol.Height{}, false, "", "", "")
				testutil.MustNoErr(t, err, "an L1")
				testutil.MustNoErr(t, db.UpdateOrderStatus(l1, string(protocol.StatusDelivered)), "the L1 delivered")
				_, err = db.Exec(`CREATE TRIGGER refuse_confirm BEFORE UPDATE OF final_count ON orders
					BEGIN SELECT RAISE(ABORT, 'the confirm fails'); END`)
				testutil.MustNoErr(t, err, "the failing confirm")
			}
			if c.land {
				probe.during = func() {
					bin := int64(4402)
					if err := db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, &bin, 1, 40); err != nil {
						t.Errorf("B lands: %v", err)
					}
					eng.recordLinesideCarrier(nodeID, "LOADER", domain.KnownCarrier("PART-B"), domain.CarrierFromLanding)
				}
			}
			_ = eng.LoadBin(nodeID, "PART-A", nil, []protocol.IngestManifestItem{{PartNumber: "PN-1", Quantity: 250}})
			rt, err := db.GetProcessNodeRuntime(nodeID)
			if err != nil || rt == nil {
				t.Fatalf("read runtime: %v", err)
			}
			if rt.LinesidePayloadCode != c.wantPart || rt.LinesideSource != string(c.wantSource) {
				t.Errorf("the seat says its cart is %q from %q, want %q from %q",
					rt.LinesidePayloadCode, rt.LinesideSource, c.wantPart, c.wantSource)
			}
		})
	}
}
