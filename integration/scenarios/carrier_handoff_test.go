// Two-book pins for a carrier released at its seat: each runs Core against
// Postgres and an Edge engine against SQLite and asserts the same number in
// both books, Core's bins.uop_remaining and the Edge's remaining_uop_cached.
// The wire legs are carried by hand rather than by the Bus, in the order a
// release races its ticks: the Edge's ticks are applied at Core as the deltas
// it would flush (stamped with the generation it holds at the tick), the
// release is Core's SyncOrClearForReleasedFenced, and Core's uop_adjustment
// outbox rows reach the Edge's handler after the ticks.
//
//go:build docker

package scenarios

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/dispatch"
	"shingocore/service"
	corestore "shingocore/store"
	corebins "shingocore/store/bins"
	coreorders "shingocore/store/orders"
	coreharness "shingocore/testharness"
	"shingocore/uop"

	edgeengine "shingoedge/engine"
	"shingoedge/store/processes"
	edgeharness "shingoedge/testharness"
	edgeuop "shingoedge/uop"
)

// twoBooks is one carrier at a line seat, known to both Core and the Edge.
type twoBooks struct {
	t        *testing.T
	core     *corestore.DB
	manifest *service.BinManifestService
	inv      *uop.InventoryDeltaService
	bins     *service.BinService
	edge     *edgeharness.Edge
	order    *coreorders.Order
	binID    int64
	payload  string
	process  int64
	style    int64
	nodeID   int64
	nodeName string // the seat's Core node name
	binType  int64
	lineNode int64
	seq      map[int64]int64 // next delta seq per generation
	applied  map[int64]bool  // Core outbox rows already handed to the Edge
}

const handoffStation = "edge.handoff"

func newTwoBooks(t *testing.T, label string, count int) *twoBooks {
	t.Helper()
	coreDB := coreharness.OpenDB(t)
	sd := coreharness.SetupStandardData(t, coreDB)
	announce := service.EpochAnnounce{Topic: "shingo.dispatch", CoreStation: "core.test"}
	manifest := service.NewBinManifestService(coreDB, announce)
	inv := uop.NewInventoryDeltaService(coreDB, manifest, announce)

	bin := &corebins.Bin{BinTypeID: sd.BinType.ID, Label: label, NodeID: &sd.LineNode.ID, Status: "staged"}
	testutil.MustNoErr(t, coreDB.CreateBin(bin), "create bin")
	m := `{"items":[{"catid":"` + sd.Payload.Code + `","qty":` + strconv.Itoa(count) + `}]}`
	testutil.MustNoErr(t, coreDB.SetBinManifest(bin.ID, m, sd.Payload.Code, count), "set manifest")
	testutil.MustNoErr(t, coreDB.ConfirmBinManifest(bin.ID, ""), "confirm manifest")
	order := &coreorders.Order{
		EdgeUUID: "handoff-" + label, StationUID: handoffStation, OrderType: dispatch.OrderTypeComplex,
		Status: dispatch.StatusStaged, PayloadCode: sd.Payload.Code, Quantity: 1,
		SourceNode: sd.LineNode.Name, DeliveryNode: sd.StorageNode.Name,
	}
	testutil.MustNoErr(t, coreDB.CreateOrder(order), "create order")
	coreharness.ClaimBinForTest(t, coreDB, bin.ID, order.ID)
	var epoch int64
	testutil.MustNoErr(t, coreDB.QueryRow(`SELECT delta_epoch FROM bins WHERE id=$1`, bin.ID).Scan(&epoch), "read epoch")

	edge := edgeharness.NewEdge(t, handoffStation)
	edge.Engine.SetInventoryDeltaSink(edgeuop.New(edge.DB, handoffStation, edge.DB, edge.DB))
	processID, err := edge.DB.CreateProcess("H-PROC-"+label, "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: sd.LineNode.Name, Code: "H1", Name: "H seat", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := edge.DB.CreateStyle("H-STYLE-"+label, "", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, edge.DB.SetActiveStyle(processID, &styleID), "set style")
	claimID, err := upsertClaimLegacySimple(edge.DB, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: sd.LineNode.Name, Role: "consume", SwapMode: "simple",
		PayloadCode: sd.Payload.Code, UOPCapacity: count,
	})
	testutil.MustNoErr(t, err, "upsert claim")
	if _, err := edge.DB.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	b := bin.ID
	testutil.MustNoErr(t, edge.DB.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &b, epoch, count), "bind the carrier")

	return &twoBooks{
		t: t, core: coreDB, manifest: manifest, inv: inv, bins: service.NewBinService(coreDB, manifest),
		edge: edge, order: order, binID: bin.ID, payload: sd.Payload.Code,
		process: processID, style: styleID, nodeID: nodeID,
		nodeName: sd.LineNode.Name, binType: sd.BinType.ID, lineNode: sd.LineNode.ID,
		seq: map[int64]int64{}, applied: map[int64]bool{},
	}
}

// tick is one consume tick on the Edge, and the delta it flushes applied at
// Core stamped with the generation the Edge held at the tick.
func (w *twoBooks) tick() {
	w.t.Helper()
	epoch := w.edgeRuntime().ActiveBinEpoch
	w.edge.Engine.Events.Emit(edgeengine.Event{Type: edgeengine.EventCounterDelta,
		Payload: edgeengine.CounterDeltaEvent{ProcessID: w.process, StyleID: w.style, Delta: 1}})
	w.seq[epoch]++
	now := time.Now().UTC()
	// A skip is the observable (the stale-drop ledger row); not a test error.
	_ = w.inv.ApplyBinUOPDelta(handoffStation, &protocol.BinUOPDelta{
		BinID: w.binID, PayloadCode: w.payload, Delta: -1, Reason: protocol.ReasonConsumeTick,
		SequenceID: w.seq[epoch], Epoch: epoch, WindowStart: now.Add(-time.Second), WindowEnd: now,
	})
}

// fence is the release's stream fence (OrderRelease.AsOf) as the wire legs
// here carry it: the generation the Edge holds, the last seq the test applied
// in it, and that scope's net (every tick here is -1), as of now. The release
// envelope's sender is the station.
func (w *twoBooks) fence() *service.ReleaseFence {
	w.t.Helper()
	epoch := w.edgeRuntime().ActiveBinEpoch
	return &service.ReleaseFence{Station: handoffStation, ReleaseFence: protocol.ReleaseFence{
		BinID: w.binID, Epoch: epoch, AsOfSeq: w.seq[epoch], AsOfNet: -w.seq[epoch], AsOfAt: time.Now().UTC(),
	}}
}

// deliverCoreAdjustments hands every uop_adjustment Core has queued for the
// bin, not yet handed over, to the Edge's handler.
func (w *twoBooks) deliverCoreAdjustments() {
	w.t.Helper()
	rows, err := w.core.Query(`SELECT id, payload FROM outbox WHERE msg_type=$1 ORDER BY id`,
		"data."+protocol.SubjectUOPAdjustment)
	if err != nil {
		w.t.Fatalf("read core outbox: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			w.t.Fatalf("scan: %v", err)
		}
		if w.applied[id] {
			continue
		}
		var env protocol.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			w.t.Fatalf("decode envelope: %v", err)
		}
		var data protocol.Data
		if err := env.DecodePayload(&data); err != nil {
			w.t.Fatalf("decode data: %v", err)
		}
		var adj protocol.UOPAdjustment
		if err := json.Unmarshal(data.Body, &adj); err != nil {
			w.t.Fatalf("decode adjustment: %v", err)
		}
		w.applied[id] = true
		if adj.BinID == w.binID {
			w.edge.Engine.HandleUOPAdjustment(adj)
		}
	}
}

func (w *twoBooks) edgeRuntime() *processes.RuntimeState {
	w.t.Helper()
	rt, err := w.edge.DB.GetProcessNodeRuntime(w.nodeID)
	if err != nil || rt == nil {
		w.t.Fatalf("read edge runtime: %v", err)
	}
	return rt
}

func (w *twoBooks) coreBin() (uopRemaining int, payload string) {
	w.t.Helper()
	if err := w.core.QueryRow(`SELECT uop_remaining, COALESCE(payload_code,'') FROM bins WHERE id=$1`,
		w.binID).Scan(&uopRemaining, &payload); err != nil {
		w.t.Fatalf("read core bin: %v", err)
	}
	return uopRemaining, payload
}

func (w *twoBooks) staleDrops() int {
	w.t.Helper()
	var n int
	if err := w.core.QueryRow(`SELECT COUNT(*) FROM bin_uop_ledger WHERE bin_id=$1 AND op='stale_epoch_dropped'`,
		w.binID).Scan(&n); err != nil {
		w.t.Fatalf("count stale drops: %v", err)
	}
	return n
}

// TestScenario_H_R1_CountReleaseTicksBeforeTheLiftLandInBothBooks pins that
// ticks are charged to the bin on the seat until the robot lifts it: a fenced
// release writes the declared count with no bump, and the generation ends at
// the lift (BinService.MoveToTransit). A count release at N with k ticks
// before the lift leaves N - k in both books, none stale-dropped.
//
// Scar: the release bumped the generation in its own transaction, so the
// ticks the Edge stamped with the generation it still held were
// stale_epoch_dropped at Core (eighteen in one run), and the release's echo
// then rewrote the Edge's count to N (HandleUOPAdjustment's absolute arm).
func TestScenario_H_R1_CountReleaseTicksBeforeTheLiftLandInBothBooks(t *testing.T) {
	t.Parallel()
	w := newTwoBooks(t, "SCN-H-R1", 100)
	w.tick()
	w.tick()

	const n, k = 98, 3
	declared := n
	if err := w.manifest.SyncOrClearForReleasedFenced(w.binID, w.order.ID, &declared,
		protocol.DispositionReleasePartial, "operator", w.fence()); err != nil {
		t.Fatalf("release at %d: %v", n, err)
	}
	for i := 0; i < k; i++ {
		w.tick()
	}
	w.deliverCoreAdjustments()

	if got := w.edgeRuntime().RemainingUOPCached; got != n-k {
		t.Errorf("Edge count = %d, want %d: the release's echo rewrote the ticks counted before the lift", got, n-k)
	}
	if got, _ := w.coreBin(); got != n-k {
		t.Errorf("Core uop_remaining = %d, want %d", got, n-k)
	}
	if got := w.staleDrops(); got != 0 {
		t.Errorf("stale_epoch_dropped = %d, want 0: a tick before the lift is the released bin's (R1)", got)
	}

	testutil.MustNoErr(t, w.bins.MoveToTransit(w.binID), "the lift")
	if got, _ := w.coreBin(); got != n-k {
		t.Errorf("Core uop_remaining after the lift = %d, want %d", got, n-k)
	}
}

// TestScenario_H_R5_ReleaseAtOneThenATickLeavesLabelledAtZero pins that a
// consume tick alone never clears a label: released at 1, one tick and the
// lift leave the bin labelled at 0 in both books, and its exit is the loader
// operator's clear. The loader's refusal of such a carrier is
// TestPin_LoaderRefusesALabelledCarrierAtZero; this pin holds the state it
// reads. An unfenced release would stale-drop the tick (Core left at 1), and
// its echo would write 1 back on the Edge.
func TestScenario_H_R5_ReleaseAtOneThenATickLeavesLabelledAtZero(t *testing.T) {
	t.Parallel()
	w := newTwoBooks(t, "SCN-H-R5", 1)

	one := 1
	testutil.MustNoErr(t, w.manifest.SyncOrClearForReleasedFenced(w.binID, w.order.ID, &one,
		protocol.DispositionReleasePartial, "operator", w.fence()), "release at 1")
	w.tick()
	w.deliverCoreAdjustments()
	if got := w.edgeRuntime().RemainingUOPCached; got != 0 {
		t.Errorf("Edge count before the lift = %d, want 0", got)
	}

	testutil.MustNoErr(t, w.bins.MoveToTransit(w.binID), "the lift")
	got, payload := w.coreBin()
	if got != 0 {
		t.Errorf("Core uop_remaining at the lift = %d, want 0 (the tick before the lift is the bin's)", got)
	}
	if payload != w.payload {
		t.Errorf("Core payload_code = %q, want %q: a consume tick never clears a label (R5)", payload, w.payload)
	}
}
