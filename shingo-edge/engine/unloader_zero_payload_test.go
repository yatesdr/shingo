package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
)

// TestUnloaderSweep_ZeroPayloadSharedWindow_ZeroReads: a shared_window
// unloader that declares no payloads (a two-stage unloader's stage-2 window) is
// offered nothing by the sweep or by a per-payload push, so it reads nothing,
// asks Core nothing and orders nothing, and an operator full request there is
// refused. The inbound source is SET, so the zeros are the payload exit and not
// the no-inbound one (TestCreateUnloaderFullIn_NoInboundSkipsAutoPull).
func TestUnloaderSweep_ZeroPayloadSharedWindow_ZeroReads(t *testing.T) {
	t.Parallel()
	db, counter := testEngineDBCounting(t)
	eng := testEngine(t, db)
	nodeID := coreUnloaderWindow(t, eng, "ZPS-W1", protocol.LoaderInfo{
		Name: "ZPS", LoaderKey: "loader:ZPS", Role: "consume", Layout: "shared_window",
		Replenishment: protocol.LoaderReplenishmentOperator, InboundSource: "FG-SUPER",
		OutboundDest: "EMPTY-TOTES",
		Positions:    []protocol.LoaderPosition{{CoreNodeName: "ZPS-W1"}},
	})
	ls, err := eng.loaderStore.Loaders(domain.RoleConsume)
	if err != nil || len(ls) != 1 || len(ls[0].PayloadSet()) != 0 {
		t.Fatalf("fixture: want one zero-payload consume loader, got %d (err %v)", len(ls), err)
	}
	holdSweep(t, eng, nil)

	counter.Reset()
	eng.pushUnloaders()
	eng.MaybeCreateUnloaderFullIn("PART-A")
	if got := counter.Count(); got != 0 {
		t.Errorf("DB statements = %d, want 0 (no read, no ask)", got)
	}

	if _, err := eng.RequestFullBin(nodeID, "PART-A", nil); err == nil || !strings.Contains(err.Error(), "not in allowed list") {
		t.Errorf("RequestFullBin at a zero-payload unloader = %v, want the allowed-list refusal", err)
	}
	active, err := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "list orders")
	if len(active) != 0 {
		t.Errorf("orders at the window = %d, want 0", len(active))
	}
	var open int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT count(*) FROM demand_origins_open`).Scan(&open), "read open episodes")
	if open != 0 {
		t.Errorf("demand episodes open = %d, want 0: a refused request is no demand", open)
	}
}
