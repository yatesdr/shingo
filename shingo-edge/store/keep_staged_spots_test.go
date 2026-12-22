package store

import (
	"errors"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// spotClaim is a two_robot claim at line, staging at staging, keeping a spare
// there when keep is set (the same node as both).
func spotClaim(styleID int64, line, staging string, keep bool) processes.NodeClaimInput {
	spot := ""
	if keep {
		spot = staging
	}
	return processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: line, Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
		PayloadCode: "PART", InboundStaging: staging, InboundSource: "MARKET", OutboundDestination: "DEST",
		KeepStagedNode: domain.Ptr(spot),
	}
}

func wantSpotRefusal(t *testing.T, err error, mustName ...string) {
	t.Helper()
	if !errors.Is(err, domain.ErrKeepStagedSpot) {
		t.Fatalf("err = %v, want the dedicated-spot refusal", err)
	}
	for _, s := range mustName {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("refusal does not name %q: %v", s, err)
		}
	}
}

// TestKeepStagedSpot_RefusedInBothSaveOrders: the dedicated-spot check at the
// store's doors (processes.CheckKeepStagedSpots) meets whichever claim is
// saved second: one naming a node that is already a kept spot, and one keeping
// a spare on a node another claim already names. The composer's door, where a
// spot moves between cells in one save, is engine
// TestSaveFlow_KeptSpotMovedBetweenCellsInOneSave's.
func TestKeepStagedSpot_RefusedInBothSaveOrders(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "KS-PROC", "KS-STYLE")

	// (a) The spot exists first; a second claim names it as its destination.
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(sid, "LINE-A", "SPOT-A", true)); err != nil {
		t.Fatalf("keep-staged claim: %v", err)
	}
	later := spotClaim(sid, "LINE-B", "STG-B", false)
	later.OutboundDestination = "SPOT-A"
	_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, later)
	wantSpotRefusal(t, err, "SPOT-A", "LINE-A", "LINE-B", "outbound_destination", "this Edge's claims")

	// (b) Two claims share plain staging, which is allowed; naming it as one's
	// keep-staged node makes the other's staging a touch on its spot.
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(sid, "LINE-C", "SHARED", false)); err != nil {
		t.Fatalf("first sharer: %v", err)
	}
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(sid, "LINE-D", "SHARED", false)); err != nil {
		t.Fatalf("shared staging without a kept spare is refused: %v", err)
	}
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(sid, "LINE-D", "SHARED", true))
	wantSpotRefusal(t, err, "SHARED", "LINE-C", "LINE-D", "inbound_staging")
	c, err := db.GetStyleNodeClaimByNode(sid, "LINE-D")
	if c = testutil.Must(t, c, err, "read LINE-D"); c == nil || c.KeepStagedNode != "" {
		t.Errorf("the refused write landed: %+v", c)
	}
}

// TestKeepStagedSpot_LinePositionAcrossStylesIsRefused: another style of the
// same process may reuse a kept spot as staging
// (TestCloneStyle_LeavesWithheldConfigurationBehind), but not as a line
// position.
func TestKeepStagedSpot_LinePositionAcrossStylesIsRefused(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, s1 := seedProcessStyle(t, db, "KS-PROC", "KS-S1")
	s2, err := db.CreateStyle("KS-S2", "", pid)
	testutil.MustNoErr(t, err, "second style")
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(s1, "LINE-1", "SPOT-L", true)); err != nil {
		t.Fatalf("keep-staged claim: %v", err)
	}
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(s2, "SPOT-L", "STG-2", false))
	wantSpotRefusal(t, err, "SPOT-L", "core_node_name", "same process")
}

// TestKeepStagedSpot_MovingABusySpotIsRefused: an order still delivering to
// the spot holds it in place; once that order is terminal the move lands.
func TestKeepStagedSpot_MovingABusySpotIsRefused(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "KS-PROC", "KS-STYLE")
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(sid, "LINE-M", "SPOT-OLD", true)); err != nil {
		t.Fatalf("keep-staged claim: %v", err)
	}
	orderID, err := db.CreateOrder("ks-refill", protocol.OrderTypeRetrieve, nil, false, 1,
		"SPOT-OLD", "", "MARKET", protocol.Height{}, true, "PART", "", "")
	testutil.MustNoErr(t, err, "refill order")

	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(sid, "LINE-M", "SPOT-NEW", true))
	wantSpotRefusal(t, err, "SPOT-OLD", "1 open order")

	if _, err := db.Exec(`UPDATE orders SET status = ? WHERE id = ?`, string(protocol.StatusCancelled), orderID); err != nil {
		t.Fatalf("finish order: %v", err)
	}
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(sid, "LINE-M", "SPOT-NEW", true)); err != nil {
		t.Fatalf("move with no open order refused: %v", err)
	}
}

// TestKeepStagedSpot_ANodeOfItsOwn: the keep-staged node is the claim's inbound
// staging, keep staged being a switch on it (claimrules.KeptSpotRefused). A
// spot of its own beside the inbound staging is refused on keep_staged_node.
// On the inbound staging, the claim's own routes may not name it, and a second
// claim in the style may not keep a spare on it too.
func TestKeepStagedSpot_ANodeOfItsOwn(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "KS-PROC", "KS-STYLE")

	own := spotClaim(sid, "LINE-O", "STG-O", false)
	own.KeepStagedNode = domain.Ptr("SPOT-O")
	_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, own)
	if err == nil || !strings.Contains(err.Error(), "keep_staged_node") {
		t.Fatalf("a spot of its own beside the inbound staging: err = %v, want the refusal on keep_staged_node", err)
	}
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(sid, "LINE-O", "SPOT-O", true)); err != nil {
		t.Fatalf("a spot on the inbound staging: %v", err)
	}

	selfTouch := spotClaim(sid, "LINE-S", "SPOT-S", true)
	selfTouch.OutboundDestination = "SPOT-S"
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, selfTouch)
	wantSpotRefusal(t, err, "SPOT-S", "LINE-S", "outbound_destination")

	second := spotClaim(sid, "LINE-T", "SPOT-O", true)
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, second)
	wantSpotRefusal(t, err, "SPOT-O", "LINE-O", "LINE-T", "keep_staged_node")
}

// TestKeepStagedSpot_ALaneIsRefused: the keep-staged node is a claim leg, so a
// lane on it is refused at the store's door like a lane on any other leg.
func TestKeepStagedSpot_ALaneIsRefused(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "KS-PROC", "KS-STYLE")
	in := spotClaim(sid, "LINE-L", "STG-L", false)
	in.KeepStagedNode = domain.Ptr("KS-LANE")
	_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{Lanes: map[string]bool{"KS-LANE": true}}, in)
	if !errors.Is(err, domain.ErrRefusedLeg) || !strings.Contains(err.Error(), "keep_staged_node") {
		t.Fatalf("err = %v, want the lane refusal on keep_staged_node", err)
	}
}

// TestSpotKeeper: a kept spot is the line's whose claim keeps it in the style
// its process runs, and, from a changeover's START to its cutover, in the style
// it is changing to. A retired claim keeps nothing, nor does a deleted node's.
func TestSpotKeeper(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, running := seedProcessStyle(t, db, "KS-PROC", "KS-RUNNING")
	made := func(id int64, err error) int64 {
		t.Helper()
		testutil.MustNoErr(t, err, "seed")
		return id
	}
	entering, other := made(db.CreateStyle("KS-ENTERING", "", pid)), made(db.CreateStyle("KS-OTHER", "", pid))
	node := map[string]int64{}
	for _, line := range []string{"LINE-A", "LINE-B"} {
		node[line] = made(db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: line,
			Code: line, Name: line, Enabled: true}))
	}
	claim := func(style int64, line, spot string) int64 {
		return made(db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spotClaim(style, line, spot, true)))
	}
	runsA, _ := claim(running, "LINE-A", "SPOT-1"), claim(running, "LINE-B", "SPOT-2")
	entersB := claim(entering, "LINE-B", "SPOT-1")
	claim(other, "LINE-A", "SPOT-3")

	want := func(when, spot, line string, id int64) {
		t.Helper()
		gotNode, gotClaim, err := processes.SpotKeeper(db.DB, spot)
		testutil.MustNoErr(t, err, "read who keeps "+spot)
		if gotNode != node[line] || gotClaim != id {
			t.Errorf("%s: %s is kept by node %d, claim %d, want %q's node %d, claim %d", when, spot, gotNode, gotClaim, line, node[line], id)
		}
	}
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &running), "run the first style")
	want("running", "SPOT-1", "LINE-A", runsA)
	want("a style nothing runs", "SPOT-3", "", 0)
	want("a node no claim keeps", "LINE-A", "", 0)

	testutil.MustNoErr(t, db.SetTargetStyle(pid, &entering), "change to the second style")
	want("from START", "SPOT-1", "LINE-B", entersB)
	want("a spot the entering style leaves", "SPOT-2", "", 0)

	testutil.MustNoErr(t, db.SetTargetStyle(pid, nil), "no changeover")
	testutil.MustNoErr(t, db.DeleteStyleNodeClaim(runsA), "retire the claim")
	want("a retired claim", "SPOT-1", "", 0)
	testutil.MustNoErr(t, db.DeleteProcessNode(node["LINE-B"]), "delete the line")
	want("a deleted line", "SPOT-2", "", 0)
}
