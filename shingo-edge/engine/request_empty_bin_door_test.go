package engine

import (
	"errors"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
)

// REQUEST EMPTY BIN ON A SWAP-MODE LINE GOES THROUGH THE PRODUCE REQUEST'S PATH.
//
// It asks the line what the produce request asks and sends the same swap; only
// the guards about the parts are left out. The request census pins the orders
// and Core calls per mode.

// liveLineRows is the line's live rows, by type.
func liveLineRows(t *testing.T, eng *Engine, nodeID int64) (complex, plain []domain.Order) {
	t.Helper()
	rows, err := eng.db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "rows")
	for _, o := range rows {
		if o.OrderType == orders.TypeComplex {
			complex = append(complex, o)
		} else {
			plain = append(plain, o)
		}
	}
	return complex, plain
}

// A bin still to be set down on the line refuses the button as it refuses both
// requests, and nothing is created.
func TestRequestEmptyBin_ABinOnItsWayRefuses(t *testing.T) {
	t.Parallel()
	eng, _, nodeID, _ := seedCell(t, protocol.ClaimRoleProduce, protocol.SwapModeSingleRobot, false,
		map[string]protocol.NodeBinInfo{ksLine: {}})
	// A live order of the line that sits in no runtime slot: only the line's own
	// rows see it.
	prior, err := eng.orderMgr.CreateMoveOrder(&nodeID, 1, ksMarket, ksLine, false, orders.Attached("prior"))
	testutil.MustNoErr(t, err, "prior order")
	testutil.MustNoErr(t, eng.db.UpdateOrderStatus(prior.ID, string(protocol.StatusQueued)), "Core has taken it")

	_, err = eng.RequestEmptyBin(nodeID, ksPart, nil)
	if err == nil || !strings.Contains(err.Error(), "already bringing a bin") {
		t.Fatalf("empty-bin request = %v, want the refusal that a bin is on its way", err)
	}
	legs, plain := liveLineRows(t, eng, nodeID)
	if len(legs) != 0 || len(plain) != 1 {
		t.Fatalf("legs=%d plain=%d after the refusal, want 0 and the prior 1", len(legs), len(plain))
	}
}

// A keep-staged line's swap lifts the spare from the spot, and the request
// orders nothing for the spot, as the produce request does: Core is asked to keep
// it once the spare is lifted.
func TestRequestEmptyBin_KeepStagedSpotIsRefilled(t *testing.T) {
	t.Parallel()
	eng, _, nodeID, _ := seedCell(t, protocol.ClaimRoleProduce, protocol.SwapModeSingleRobot, true,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {Occupied: true}})

	_, err := eng.RequestEmptyBin(nodeID, ksPart, nil)
	testutil.MustNoErr(t, err, "empty-bin request")

	legs, plain := liveLineRows(t, eng, nodeID)
	if len(legs) != 1 {
		t.Fatalf("swap legs = %d, want the one single-robot leg", len(legs))
	}
	if len(plain) != 0 {
		t.Errorf("the request made plain orders %v for the spot, want none", plain)
	}
}

// An armed changeover refuses outgoing-style relief at both buttons.
func TestRequestEmptyBin_BlockedForOutgoingStyleDuringChangeover(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, styleID, _ := seedProduceNode(t, db, "two_robot")
	eng := testEngine(t, db)
	otherStyleID, err := db.CreateStyle("CO-TARGET", "target", processID)
	testutil.MustNoErr(t, err, "create target style")
	fromStyle := styleID
	_, err = eng.changeoverService.Create(processID, &fromStyle, otherStyleID, "test", "", nil, nil, nil)
	testutil.MustNoErr(t, err, "create changeover")

	_, err = eng.RequestEmptyBin(nodeID, "WIDGET-A", nil)
	var armed *ChangeoverArmedError
	if !errors.As(err, &armed) {
		t.Fatalf("empty-bin request = %v, want the armed-changeover refusal", err)
	}
	if n := countOrdersByType(t, db, string(protocol.OrderTypeComplex)); n != 0 {
		t.Errorf("complex orders = %d after the refusal, want 0", n)
	}
}

// The empty on a swap-mode line is the claim's, so the button needs no payload
// code: one it never read was required and checked anyway.
func TestRequestEmptyBin_SwapModeNeedsNoPayloadCode(t *testing.T) {
	t.Parallel()
	eng, _, nodeID, _ := seedCell(t, protocol.ClaimRoleProduce, protocol.SwapModeSingleRobot, false,
		map[string]protocol.NodeBinInfo{ksLine: {}})

	_, err := eng.RequestEmptyBin(nodeID, "", nil)
	testutil.MustNoErr(t, err, "empty-bin request with no payload code")
	if legs, _ := liveLineRows(t, eng, nodeID); len(legs) != 1 || legs[0].PayloadCode != ksPart {
		t.Fatalf("swap legs %+v, want the one for the claim's part %s", legs, ksPart)
	}
}

// A produce claim stored with a mode outside the configurable set (the retired
// "simple", or blank: no door writes one now, and neither plant holds one) is
// refused, and nothing is created. It used to take a legacy arm of its own: one
// plain retrieve of an empty, with its own in-flight check.
func TestRequestEmptyBin_AModeOutsideTheConfigurableSetIsRefused(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"simple", ""} {
		db := testEngineDB(t)
		_, nodeID, _, claimID := seedProduceNode(t, db, "two_robot")
		eng := testEngine(t, db)
		_, err := db.Exec(`UPDATE style_node_claims SET swap_mode = ? WHERE id = ?`, mode, claimID)
		testutil.MustNoErr(t, err, "store a retired mode")

		_, err = eng.RequestEmptyBin(nodeID, "WIDGET-A", nil)
		if err == nil || !strings.Contains(err.Error(), "no request") {
			t.Errorf("mode %q: empty-bin request = %v, want the refusal", mode, err)
		}
		if n := countOrdersByType(t, db, string(protocol.OrderTypeRetrieve)); n != 0 {
			t.Errorf("mode %q: retrieve orders = %d after the refusal, want 0", mode, n)
		}
	}
}

// TestRequestEmptyBin_LoaderPullsFromItsInboundSource: REQUEST EMPTY at a
// produce manual_swap loader pulls the empty from the Core loader's
// InboundSource, the same field RequestFullBin reads on the consume side. The
// stored claim names EMPTY-SUPER and the Core loader LOADER-SRC; the loader's
// wins (the claim the engine acts on at a loader node is built from the Core
// loader, claimAtNode). A loader that names no inbound source sends the
// retrieve with no source group (Core then plans it from any compatible
// empty); the operator's request is not refused for it.
func TestRequestEmptyBin_LoaderPullsFromItsInboundSource(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, inbound string }{
		{"loader names a source", "LOADER-SRC"},
		{"loader names none", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng := testEngine(t, db)
			answerLoaderAsks(t, eng)
			nodeID := seedCapManualSwap(t, db, "RES-PROC", "RES-LOADER", protocol.ClaimRoleProduce, []string{"P1"}, 0, false)
			info := sharedLoaderInfo("RES-LOADER", "produce", "operator", "P1", 0, 0)
			info.InboundSource = tc.inbound
			seedCoreLoader(t, eng, info)

			order, err := eng.RequestEmptyBin(nodeID, "P1", nil)
			testutil.MustNoErr(t, err, "request empty")
			if !order.RetrieveEmpty || order.OrderType != orders.TypeRetrieve {
				t.Fatalf("order = %s retrieve_empty=%v, want a retrieve of an empty", order.OrderType, order.RetrieveEmpty)
			}
			if order.SourceNode != tc.inbound {
				t.Errorf("source group = %q, want the loader's inbound source %q", order.SourceNode, tc.inbound)
			}
		})
	}
}
