// Package scenarios holds the end-to-end tests that run an Edge and a Core
// together over the harness Bus, each against a real test database (SQLite for
// the Edge, Postgres in a container for Core), and assert on bin records,
// order rows and runtime state: what survives a restart and what an operator
// sees. The docker tag matches Core's: without it these files are not built.
//
//go:build docker

package scenarios

import (
	"strings"
	"testing"

	"shingo/integration/harness"
	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/dispatch"
	corebins "shingocore/store/bins"
	corenodes "shingocore/store/nodes"
	coreorders "shingocore/store/orders"
	corepayloads "shingocore/store/payloads"
	coreharness "shingocore/testharness"

	edgeharness "shingoedge/testharness"
)

// TestScenario_PartialReleaseLandsBinWithCorrectManifest: a bin at the line,
// claimed by a staged complex order, is released by the Edge with
// RemainingUOP 300 (SEND PARTIAL BACK). The OrderRelease crosses the Bus as
// real JSON into Core's ingestor, Dispatcher.HandleOrderRelease and
// BinManifestService.SyncOrClearForReleased, against real Postgres. Core's bin
// then reads uop_remaining 300, its manifest rebuilt to one line naming the
// template's part number and no qty (the count is uop_remaining), its
// payload_code and its claim kept (ApplyArrival unclaims at the next arrival).
// The Edge's seating of the partial count that comes back is
// TestRuntimeBinding_DeliveredFlipsCacheAndPointers.
func TestScenario_PartialReleaseLandsBinWithCorrectManifest(t *testing.T) {
	t.Parallel()
	// ── Core setup ─────────────────────────────────────────────────
	coreDB := coreharness.OpenDB(t)
	sd := coreharness.SetupStandardData(t, coreDB)

	// Bin at the line, full from a previous cycle. Confirmed manifest
	// is the pre-condition for any release path — an unconfirmed bin
	// wouldn't be eligible.
	bin := &corebins.Bin{
		BinTypeID: sd.BinType.ID,
		Label:     "BIN-SCN-PART",
		NodeID:    &sd.LineNode.ID,
		Status:    "staged",
	}
	testutil.MustNoErr(t, coreDB.CreateBin(bin), "create bin")
	// A payload whose CODE and template PART NUMBER differ. The reconstruction
	// writes part numbers, and sd.Payload is code "PART-A" with no template
	// lines at all — so the assertion below could be satisfied by either
	// identifier, and the rebuild could not run for want of a part list.
	pay := &corepayloads.Payload{Code: "SCN-PART-PAYLOAD", UOPCapacity: 1000}
	testutil.MustNoErr(t, coreDB.CreatePayload(pay), "create payload")
	const wantPart = "SCN-PART-1"
	testutil.MustNoErr(t, coreDB.CreatePayloadManifestItem(&corepayloads.ManifestItem{
		PayloadID: pay.ID, PartNumber: wantPart, PartsPerCycle: 1,
	}, ""), "create template line")
	const fullManifest = `{"items":[{"catid":"STALE-PART","qty":1000}]}`
	testutil.MustNoErr(t, coreDB.SetBinManifest(bin.ID, fullManifest, pay.Code, 1000), "set manifest")
	testutil.MustNoErr(t, coreDB.ConfirmBinManifest(bin.ID, ""), "confirm manifest")

	// Staged complex order claiming the bin. The release path requires
	// Status=Staged AND claimed_by=order.ID.
	order := &coreorders.Order{
		EdgeUUID:     "scenario-partial-1",
		StationUID:   "edge.test",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       dispatch.StatusStaged,
		Quantity:     1,
		SourceNode:   sd.LineNode.Name,
		DeliveryNode: "OUTBOUND-DEST",
		PayloadCode:  pay.Code,
		StepsJSON: `[{"action":"wait","node":"` + sd.LineNode.Name + `"},` +
			`{"action":"pickup","node":"` + sd.LineNode.Name + `"},` +
			`{"action":"dropoff","node":"OUTBOUND-DEST"}]`,
	}
	testutil.MustNoErr(t, coreDB.CreateOrder(order), "create order")
	// CreateOrder writes the order's status as given, so the row is born
	// staged; claimed_by, the release path's other guard, comes next.
	// Reserve→claim→confirm: a bare ClaimBin fails the demoted-CAS seatbelt
	// (needs a pending reservation for this order+bin).
	coreharness.ClaimBinForTest(t, coreDB, bin.ID, order.ID)

	// Need the OUTBOUND-DEST node for step resolution downstream
	// (HandleOrderRelease reads steps to figure out post-wait segments).
	outNode := &corenodes.Node{Name: "OUTBOUND-DEST", Enabled: true}
	testutil.MustNoErr(t, coreDB.CreateNode(outNode), "create outbound node")

	// Build the Core dispatcher and main's tables over it (no engine),
	// routing the release alone, with no inbox dedup. The trackingBackend
	// captures fleet calls so we can assert them if needed (not used
	// by this scenario but sets up the dispatcher correctly).
	backend := coreharness.NewTrackingBackend()
	emitter := &noopEmitter{}
	dispatcher := dispatch.NewDispatcher(coreDB, backend, emitter, "core", "shingo.dispatch", nil)
	core := coreharness.NewTables(t, coreDB, dispatcher,
		coreharness.RoutesOnly(protocol.TypeOrderRelease), coreharness.NoInboxDedup())

	// ── Edge setup ─────────────────────────────────────────────────
	// Edge side is minimal: we just need an outbox to enqueue from
	// and an ingestor that won't panic on inbound messages we don't
	// care about for this scenario.
	edgeDB := edgeharness.OpenDB(t)
	// Edge side ignores all inbound — this scenario only enqueues from
	// Edge and asserts Core's side. The bus needs *something* as an
	// ingestor; an unrouted Ingestor decodes and drops, which is fine.
	edgeIngestor := protocol.NewIngestor(nil)

	// ── Wire the bus ───────────────────────────────────────────────
	bus := harness.NewBus(t,
		harness.EdgeSide{
			EdgeStore:    edgeDB,
			EdgeIngestor: edgeIngestor,
		},
		harness.CoreSide{
			CoreStore:    coreDB,
			CoreIngestor: core.Ingestor,
		},
	)

	// ── Cycle 1: operator releases bin with PARTIAL 300 ────────────
	const partialUOP = 300
	v := partialUOP
	releasePayload := &protocol.OrderRelease{
		OrderUUID:    "scenario-partial-1",
		RemainingUOP: &v,
		CalledBy:     "operator-test",
	}
	env, err := protocol.NewEnvelope(
		protocol.TypeOrderRelease,
		protocol.Address{Role: protocol.RoleEdge, Station: "edge.test"},
		protocol.Address{Role: protocol.RoleCore},
		releasePayload,
	)
	testutil.MustNoErr(t, err, "build envelope")
	encoded, err := env.Encode()
	testutil.MustNoErr(t, err, "encode envelope")
	if _, err := edgeDB.EnqueueOutbox(encoded, protocol.TypeOrderRelease); err != nil {
		t.Fatalf("enqueue release on Edge outbox: %v", err)
	}

	// ── Pump: Edge → Wire → Core ───────────────────────────────────
	delivered := bus.PumpEdgeOutbox()
	if delivered != 1 {
		t.Fatalf("delivered = %d, want 1", delivered)
	}

	// ── Assert bin record post-release ─────────────────────────────
	got, err := coreDB.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin")

	// uop_remaining synced to the operator's declared value.
	if got.UOPRemaining != partialUOP {
		t.Errorf("UOPRemaining = %d, want %d (#15: SyncOrClearForReleased should sync)",
			got.UOPRemaining, partialUOP)
	}

	// payload_code kept on a partial release (only RELEASE EMPTY clears it).
	if got.PayloadCode != pay.Code {
		t.Errorf("PayloadCode = %q, want %q (preserved on partial)",
			got.PayloadCode, pay.Code)
	}

	// The manifest is rebuilt to one line naming the template's part number.
	if got.Manifest == nil {
		t.Fatal("Manifest = nil; want reconstructed single-payload manifest")
	}
	parsed, err := got.ParseManifest()
	testutil.MustNoErr(t, err, "parse manifest")
	if len(parsed.Items) != 1 {
		t.Fatalf("manifest items = %d, want 1 (single-payload normalization)",
			len(parsed.Items))
	}
	item := parsed.Items[0]
	if item.PartNumber != wantPart {
		t.Errorf("manifest part number = %q, want %q (the template's part_number). The pre-release "+
			"list named STALE-PART, so this also proves the rebuild fired rather than the "+
			"prior manifest being preserved.", item.PartNumber, wantPart)
	}
	// The line carries no count of its own — uop_remaining, asserted above, is
	// the count, and the part count derives from it (protocol.ManifestItem's
	// count rule). A second copy on the manifest is what went stale as the
	// bin drained.
	if strings.Contains(*got.Manifest, `"qty"`) {
		t.Errorf("reconstructed manifest carries a qty key: %s", *got.Manifest)
	}

	// claimed_by must still point at this order (release does not
	// unclaim — that's ApplyArrival's job, which runs at the bin's
	// next physical arrival).
	if got.ClaimedBy == nil || *got.ClaimedBy != order.ID {
		t.Errorf("ClaimedBy = %v, want %d (preserved through release)",
			got.ClaimedBy, order.ID)
	}

	// Edge outbox should be drained.
	pending, _ := edgeDB.ListPendingOutbox(10)
	if len(pending) != 0 {
		t.Errorf("Edge outbox after pump = %d pending, want 0", len(pending))
	}
}

// noopEmitter satisfies the dispatch.Emitter interface for tests that
// don't care about emitted events. Mirrors the test pattern in Core's
// own dispatcher_test.go (mockEmitter) without re-exporting that test
// type across packages.
type noopEmitter struct{}

func (noopEmitter) EmitOrderReceived(_ int64, _, _ string, _ protocol.OrderType, _, _ string) {
}
func (noopEmitter) EmitOrderDispatched(_ int64, _, _, _ string)             {}
func (noopEmitter) EmitOrderFailed(_ int64, _, _, _, _ string, _ *int64)    {}
func (noopEmitter) EmitOrderSkipped(_ int64, _, _, _, _ string)             {}
func (noopEmitter) EmitOrderCancelled(_ int64, _, _, _, _ string, _ *int64) {}
func (noopEmitter) EmitOrderCompleted(_ int64, _, _ string, _ *int64)       {}
func (noopEmitter) EmitOrderResumed(_ int64, _, _ string)                   {}
func (noopEmitter) EmitOrderFaulted(_ int64, _, _, _ string)                {}
func (noopEmitter) EmitOrderFaultedRecovered(_ int64, _, _, _ string)       {}
func (noopEmitter) EmitBinHeld(int64)                                       {}

// ProjectOrder is a no-op here for the same reason as the rest: these scenarios
// assert on database state, not on what went out to an Edge.
func (noopEmitter) ProjectOrder(_ string, _ protocol.OrderProjection) {}
