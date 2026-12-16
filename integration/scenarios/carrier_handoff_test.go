// A carrier at a line seat known to both books, Core's bins.uop_remaining and
// the Edge's remaining_uop_cached: Core against Postgres and an Edge engine
// against SQLite. The declaration rig (newDeclRig) carries the wire legs
// between them.
//
//go:build docker

package scenarios

import (
	"strconv"
	"testing"

	"shingo/protocol/testutil"

	"shingocore/dispatch"
	"shingocore/service"
	corestore "shingocore/store"
	corebins "shingocore/store/bins"
	coreorders "shingocore/store/orders"
	coreharness "shingocore/testharness"

	"shingoedge/store/processes"
	edgeharness "shingoedge/testharness"
	edgeuop "shingoedge/uop"
)

// twoBooks is one carrier at a line seat, known to both Core and the Edge.
type twoBooks struct {
	t        *testing.T
	core     *corestore.DB
	manifest *service.BinManifestService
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
}

const handoffStation = "edge.handoff"

func newTwoBooks(t *testing.T, label string, count int) *twoBooks {
	t.Helper()
	coreDB := coreharness.OpenDB(t)
	sd := coreharness.SetupStandardData(t, coreDB)
	announce := service.EpochAnnounce{Topic: "shingo.dispatch", CoreStation: "core.test"}
	manifest := service.NewBinManifestService(coreDB, announce)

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
		t: t, core: coreDB, manifest: manifest, bins: service.NewBinService(coreDB, manifest),
		edge: edge, order: order, binID: bin.ID, payload: sd.Payload.Code,
		process: processID, style: styleID, nodeID: nodeID,
		nodeName: sd.LineNode.Name, binType: sd.BinType.ID, lineNode: sd.LineNode.ID,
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
