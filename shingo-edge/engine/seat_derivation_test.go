package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// TestLooseSave_KeepsAClaimedBackRow: the press of claimOnlyPairedLine, its
// back position put on no screen by a loose-positions save, a cart bound
// there and a person's settings set (a light curtain, a station counter, the
// auto-reorder off), then a second loose save that leaves it out. A live
// claim of a live style names the back position as its pair, so it stays a
// seat: the save keeps the row and the cart on it, takes it off the
// positions, and clears the settings, as the removal warning says.
//
// Scar: the loose save retired the back position a claim names, and the cart
// on it was forgotten.
func TestLooseSave_KeepsAClaimedBackRow(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	processID, _, _, _ := claimOnlyPairedLine(t, db, eng)
	_, err := eng.stationService.SetLoosePositions(processID, []string{"SYN-BACK"})
	testutil.MustNoErr(t, err, "the back position on no screen")
	back, err := db.GetProcessNodeByCoreNodeName("SYN-BACK")
	testutil.MustNoErr(t, err, "the back position's row")
	bin := int64(9961)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(back.ID, nil, &bin, 1, 30), "a cart at the back")
	_, err = db.Exec(`UPDATE process_nodes SET curtain_enabled = 1, curtain_plc_name = 'SYN-PLC',
		curtain_tag_name = 'SYN-TAG', curtain_safe_value = 1, line_counter_id = 7 WHERE id = ?`, back.ID)
	testutil.MustNoErr(t, err, "a person's curtain and counter at the back")
	for _, k := range domain.Keepers {
		_, err = processes.HoldKeeper(db.DB, back.ID, processes.KeeperHoldRow{Keeper: k, Held: domain.HoldPerson,
			At: time.Now(), By: "SYN", Why: "Cancelled an order"})
		testutil.MustNoErr(t, err, "a person's hold at the back")
	}

	_, err = eng.stationService.SetLoosePositions(processID, nil)
	testutil.MustNoErr(t, err, "the loose save that leaves it out")

	n, err := db.GetProcessNodeByCoreNodeName("SYN-BACK")
	switch {
	case err != nil:
		t.Fatalf("SYN-BACK has no row after the loose save: %v", err)
	case n.DeletedAt != nil || n.ID != back.ID:
		t.Errorf("the loose save retired SYN-BACK (node %d), which a live claim names as its pair: the next "+
			"landing there binds a retired row or a new one, and the cart on it is forgotten", back.ID)
	}
	seats, err := db.ProcessNodesHoldingBin(bin)
	testutil.MustNoErr(t, err, "the seats holding the cart")
	if len(seats) != 1 || seats[0].ID != back.ID {
		t.Errorf("the cart is bound at %d seats after the loose save, want SYN-BACK's (node %d)", len(seats), back.ID)
	}
	positions, err := db.ListProcessPositionsByProcess(processID)
	testutil.MustNoErr(t, err, "the positions")
	for _, p := range positions {
		if p.CoreNodeName == "SYN-BACK" {
			t.Errorf("SYN-BACK is still a position after the save that left it out")
		}
	}
	// The columns, not Node: a counter binding to no counter reads as unbound.
	var settings string
	testutil.MustNoErr(t, db.QueryRow(`SELECT curtain_enabled || ',' || curtain_plc_name || ',' || curtain_tag_name
		|| ',' || COALESCE(curtain_safe_value, '-') || ',' || COALESCE(line_counter_id, '-')
		FROM process_nodes WHERE id = ?`, back.ID).Scan(&settings), "the seat's settings")
	if settings != "0,,,-,-" {
		t.Errorf("the kept seat keeps a person's curtain or counter: %s, want 0,,,-,-", settings)
	}
	rt, err := db.GetProcessNodeRuntime(back.ID)
	testutil.MustNoErr(t, err, "the seat's runtime")
	var rows int
	testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM keeper_states WHERE process_node_id = ?`, back.ID).Scan(&rows),
		"the seat's keeper rows")
	if rt.AutoReorder.Held != domain.HoldNone || rows != 0 {
		t.Errorf("the kept seat keeps the auto-reorder hold %q and %d keeper rows, want none", rt.AutoReorder.Held, rows)
	}
}

// TestSeat_AnotherProcessesSaveIsNotRefused: a back position one process's
// claims name, put on another process's screen. The claim's seat is the
// first process's bookkeeping, not a position, so the save is not refused by
// the one-slot rule.
func TestSeat_AnotherProcessesSaveIsNotRefused(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	claimOnlyPairedLine(t, db, eng)
	other, err := db.CreateProcess("SYN-OTHER-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "other process")
	screen, err := db.CreateOperatorStation(stations.Input{ProcessID: other, Code: "SYN-OTHER-SCREEN",
		Name: "SYN-OTHER-SCREEN", Enabled: true})
	testutil.MustNoErr(t, err, "other screen")

	if _, err := eng.stationService.SetNodes(screen, []string{"SYN-BACK"}); err != nil {
		t.Fatalf("another process's screen taking SYN-BACK is refused: %v", err)
	}
}

// TestSeat_ASaveThatReleasesASlotSeatsTheClaimsWaitingOnIt: another process's
// screen holds SYN-BACK when the press of claimOnlyPairedLine saves its
// claims, so the press gets no seat there (one slot, one process). That
// process's save then takes SYN-BACK off its screen: in the same save the
// press's claims get their seat, and a cart Core sets down there binds at it.
//
// Scar: the seat waited for the press's next claim save or a reboot, and a
// cart landing at SYN-BACK in between bound at the other process's retired row.
func TestSeat_ASaveThatReleasesASlotSeatsTheClaimsWaitingOnIt(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	other, err := db.CreateProcess("SYN-OTHER-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "other process")
	screen, err := db.CreateOperatorStation(stations.Input{ProcessID: other, Code: "SYN-OTHER-SCREEN",
		Name: "SYN-OTHER-SCREEN", Enabled: true})
	testutil.MustNoErr(t, err, "other screen")
	_, err = eng.stationService.SetNodes(screen, []string{"SYN-OTHER-FRONT", "SYN-BACK"})
	testutil.MustNoErr(t, err, "the other process's screen takes SYN-BACK")
	press, _, _, _ := claimOnlyPairedLine(t, db, eng)
	pressSeat := func() *processes.Node {
		nodes, err := db.ListProcessNodesByProcess(press)
		testutil.MustNoErr(t, err, "the press's rows")
		for i := range nodes {
			if nodes[i].CoreNodeName == "SYN-BACK" && nodes[i].DeletedAt == nil {
				return &nodes[i]
			}
		}
		return nil
	}
	if seat := pressSeat(); seat != nil {
		t.Fatalf("the press has a row at SYN-BACK (node %d) while another process's screen holds it: "+
			"the test needs the press waiting on the slot", seat.ID)
	}

	_, err = eng.stationService.SetNodes(screen, []string{"SYN-OTHER-FRONT"})
	testutil.MustNoErr(t, err, "the other process's save that takes SYN-BACK off its screen")

	seat := pressSeat()
	if seat == nil {
		t.Fatalf("the press has no seat at SYN-BACK after the save that released the slot: its claims name " +
			"SYN-BACK as the pair, and a landing there before its next claim save or a reboot binds at the " +
			"other process's retired row")
	}
	eng.HandleBinLanded(protocol.BinLanded{BinID: 9971, CoreNodeName: "SYN-BACK", Count: 30, Epoch: 1,
		PayloadCode: "SYN-PART-OLD", PayloadKnown: true, PlacedSeq: testPlacedSeq.Add(1)})
	seats, err := db.ProcessNodesHoldingBin(9971)
	testutil.MustNoErr(t, err, "the seats holding the cart")
	if len(seats) != 1 || seats[0].ID != seat.ID {
		t.Errorf("the cart is bound at %d seats, want the press's seat at SYN-BACK (node %d)", len(seats), seat.ID)
	}
}

// TestSeat_ASequentialSideStartsDark: a sequential pair whose screen holds one
// side (SYN-SEQ-A) and whose other side (SYN-SEQ-B) only the claims name. The
// claim save makes B a seat, and B starts dark: the line stays on A, the side
// a person's screen holds, and B takes the line only when a release flips it.
func TestSeat_ASequentialSideStartsDark(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	processID, err := db.CreateProcess("SYN-SEQ-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	screen, err := db.CreateOperatorStation(stations.Input{ProcessID: processID, Code: "SYN-SEQ-SCREEN",
		Name: "SYN-SEQ-SCREEN", Enabled: true})
	testutil.MustNoErr(t, err, "screen")
	_, err = eng.stationService.SetNodes(screen, []string{"SYN-SEQ-A"})
	testutil.MustNoErr(t, err, "the person's screen")
	style, err := db.CreateStyle("SYN-SEQ-STYLE", "", processID)
	testutil.MustNoErr(t, err, "style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &style), "run the style")
	for _, side := range [][2]string{{"SYN-SEQ-A", "SYN-SEQ-B"}, {"SYN-SEQ-B", "SYN-SEQ-A"}} {
		_, err := eng.styleService.UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: style, CoreNodeName: side[0], PairedCoreNode: side[1],
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSequential,
			PayloadCode: "SYN-SEQ-PART", UOPCapacity: 30, InboundSource: "SYN-SEQ-SOURCE",
			OutboundDestination: "SYN-SEQ-OUT",
		})
		testutil.MustNoErr(t, err, "claim at "+side[0])
	}

	pulled := map[string]string{}
	for _, name := range []string{"SYN-SEQ-A", "SYN-SEQ-B"} {
		n, err := db.GetProcessNodeByCoreNodeName(name)
		if err != nil {
			pulled[name] = "no row"
			continue
		}
		rt, err := db.GetProcessNodeRuntime(n.ID)
		switch {
		case err != nil || rt == nil:
			pulled[name] = "no seat"
		case rt.ActivePull:
			pulled[name] = "pulled"
		default:
			pulled[name] = "dark"
		}
	}
	if pulled["SYN-SEQ-A"] != "pulled" || pulled["SYN-SEQ-B"] != "dark" {
		t.Errorf("sequential pair after the claim save: A %s, B %s; want A pulled, B dark",
			pulled["SYN-SEQ-A"], pulled["SYN-SEQ-B"])
	}
}

// TestCreateNode_AdoptsADerivedSeat: the API's create (POST /api/process-nodes)
// at a node the claims made a seat, with a cart bound there. The create takes
// the seat's row as a person's position, mark cleared, and the cart stays
// bound to it; a second live row for the process and node cannot exist.
func TestCreateNode_AdoptsADerivedSeat(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	processID, _, _, _ := claimOnlyPairedLine(t, db, eng)
	seat, err := db.GetProcessNodeByCoreNodeName("SYN-BACK")
	testutil.MustNoErr(t, err, "the back position's seat")
	bin := int64(9971)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(seat.ID, nil, &bin, 1, 30), "a cart at the back")

	id, err := eng.processService.CreateNode(processes.NodeInput{ProcessID: processID, CoreNodeName: "SYN-BACK",
		Name: "SYN-BACK", Enabled: true})
	if err != nil {
		t.Fatalf("the API's create at a seat the claims made is refused: %v", err)
	}
	if id != seat.ID {
		t.Errorf("the create made node %d beside the seat's row %d, want the seat's row adopted", id, seat.ID)
	}
	positions, err := db.ListProcessPositionsByProcess(processID)
	testutil.MustNoErr(t, err, "the positions")
	var listed bool
	for _, p := range positions {
		listed = listed || p.ID == seat.ID
	}
	if !listed {
		t.Errorf("the adopted row is not a position: its derived mark stayed")
	}
	seats, err := db.ProcessNodesHoldingBin(bin)
	testutil.MustNoErr(t, err, "the seats holding the cart")
	if len(seats) != 1 || seats[0].ID != seat.ID {
		t.Errorf("the cart is bound at %d seats after the create, want the adopted row's", len(seats))
	}
}

// TestBoot_DerivesTheSeats: claims written with no door that derives (straight
// to the store, as a database from a build before the seat derivation holds
// them), then an engine started on it. Boot gives the press's back position
// its seat before anything lands there.
func TestBoot_DerivesTheSeats(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, err := db.CreateProcess("SYN-BOOT-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	style, err := db.CreateStyle("SYN-BOOT-STYLE", "", processID)
	testutil.MustNoErr(t, err, "style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &style), "run the style")
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: style, CoreNodeName: "SYN-BOOT-FRONT", PairedCoreNode: "SYN-BOOT-BACK",
		Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
		PayloadCode: "SYN-BOOT-PART", UOPCapacity: 30, InboundSource: "SYN-EMPTIES", OutboundDestination: "SYN-MARKET",
	})
	testutil.MustNoErr(t, err, "the claim, straight to the store")
	if _, err := db.GetProcessNodeByCoreNodeName("SYN-BOOT-BACK"); err == nil {
		t.Fatal("fixture: the back position has a row before boot")
	}

	eng := New(Config{AppConfig: &config.Config{}, DB: db, LogFunc: t.Logf})
	eng.Start()
	t.Cleanup(eng.Stop)

	for _, name := range []string{"SYN-BOOT-FRONT", "SYN-BOOT-BACK"} {
		n, err := db.GetProcessNodeByCoreNodeName(name)
		if err != nil {
			t.Errorf("%s has no row after boot: the claims name it, so it is a seat", name)
			continue
		}
		if !n.Derived || n.OperatorStationID != nil {
			t.Errorf("%s after boot: derived %v, screen %v; want a derived seat on no screen", name, n.Derived,
				n.OperatorStationID)
		}
	}
}

// TestBoot_EverySeatIsOnTheWatchList: TestBoot_DerivesTheSeats' press, a line
// with no person's position (its claim's node and pair derived seats, its
// market a claim place), and a second line whose screen holds one person's
// position and whose claim at a node no person put on a screen (a derived
// seat) names a spot kept staged and an outbound staging. The list Core is
// sent at boot names every seat, a person's or derived, and every claim place
// of both lines; the staging, keep-staged and market places stay places, not
// seats; the screen's board reads the nodes it read before the seats were
// derived. A claim saved after boot at a new node is on the next list.
//
// Scar: a derived seat was on no watch list, so the seat repair had no word on
// it and a decision there read "not on the watch list".
func TestBoot_EverySeatIsOnTheWatchList(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := New(Config{AppConfig: &config.Config{}, DB: db, LogFunc: t.Logf})
	running := func(processID int64, name string) int64 {
		t.Helper()
		style, err := db.CreateStyle(name, "", processID)
		testutil.MustNoErr(t, err, "style "+name)
		testutil.MustNoErr(t, db.SetActiveStyle(processID, &style), "run "+name)
		return style
	}
	press, err := db.CreateProcess("SYN-WATCH-PRESS", "", "", "", false)
	testutil.MustNoErr(t, err, "the press")
	pressStyle := running(press, "SYN-WATCH-PRESS-STYLE")
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: pressStyle, CoreNodeName: "SYN-WA-FRONT", PairedCoreNode: "SYN-WA-BACK",
		Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
		PayloadCode: "SYN-WATCH-PART", UOPCapacity: 30, InboundSource: "SYN-EMPTIES", OutboundDestination: "SYN-WA-MARKET",
	})
	testutil.MustNoErr(t, err, "the press's claim, straight to the store")
	line, err := db.CreateProcess("SYN-WATCH-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "the line")
	screen, err := db.CreateOperatorStation(stations.Input{ProcessID: line, Code: "SYN-WATCH-SCREEN",
		Name: "SYN-WATCH-SCREEN", Enabled: true})
	testutil.MustNoErr(t, err, "screen")
	_, err = eng.stationService.SetNodes(screen, []string{"SYN-WB-ONE"})
	testutil.MustNoErr(t, err, "the person's screen")
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: running(line, "SYN-WATCH-LINE-STYLE"), CoreNodeName: "SYN-WB-TWO",
		Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
		PayloadCode: "SYN-WATCH-PART", UOPCapacity: 30, InboundSource: "SYN-SOURCE", OutboundDestination: "SYN-WB-OUT",
		InboundStaging: "SYN-WB-STAGE", KeepStagedNode: domain.Ptr("SYN-WB-STAGE"), OutboundStaging: "SYN-WB-STAGE-OUT",
	})
	testutil.MustNoErr(t, err, "the line's claim, straight to the store")
	board := eng.stationService.BinNodes(screen)
	if !slices.Equal(board, []string{"SYN-WB-ONE"}) {
		t.Fatalf("fixture: the screen's board reads %v before boot, want [SYN-WB-ONE]", board)
	}

	eng.Start()
	t.Cleanup(eng.Stop)

	for _, name := range []string{"SYN-WA-FRONT", "SYN-WA-BACK", "SYN-WB-TWO"} {
		if n, err := db.GetProcessNodeByCoreNodeName(name); err != nil || !n.Derived {
			t.Fatalf("fixture: %s is not a derived seat after boot (%v)", name, err)
		}
	}
	for _, name := range []string{"SYN-WA-MARKET", "SYN-WB-STAGE", "SYN-WB-STAGE-OUT"} {
		if _, err := db.GetProcessNodeByCoreNodeName(name); err == nil {
			t.Errorf("%s has a row after boot: a market, a staging and a spot kept staged are watched, not "+
				"seats (processes.seatKinds)", name)
		}
	}
	if got := eng.stationService.BinNodes(screen); !slices.Equal(got, board) {
		t.Errorf("the screen's board reads %v after the seats were derived, want %v: a seat is on the watch "+
			"list, not on a board (buildBinNodes reads positions only)", got, board)
	}
	var sent []string
	eng.PublishBinWatchAtBoot(func(l *protocol.BinWatchList) error { sent = l.Nodes; return nil })
	want := []string{"SYN-WA-BACK", "SYN-WA-FRONT", "SYN-WA-MARKET", "SYN-WB-ONE", "SYN-WB-STAGE",
		"SYN-WB-STAGE-OUT", "SYN-WB-TWO"}
	if !slices.Equal(sent, want) {
		t.Errorf("the list Core is sent at boot: %v, want %v: every live seat, a person's or derived, and the "+
			"claim places of every process with one (StationService.heldBinNodes)", sent, want)
	}

	_, err = eng.styleService.UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: pressStyle, CoreNodeName: "SYN-WA-SIDE", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "SYN-WATCH-PART", UOPCapacity: 30,
		InboundSource: "SYN-SOURCE", OutboundDestination: "SYN-WA-OUT",
	})
	testutil.MustNoErr(t, err, "a claim saved after boot")
	if n, err := db.GetProcessNodeByCoreNodeName("SYN-WA-SIDE"); err != nil || !n.Derived {
		t.Fatalf("fixture: the claim save made no seat at SYN-WA-SIDE (%v)", err)
	}
	if got := eng.stationService.WatchedBinNodes(); !slices.Contains(got, "SYN-WA-SIDE") {
		t.Errorf("the watch list after a claim save made a seat at SYN-WA-SIDE: %v, want it named: the "+
			"derivation that makes a seat should drop the held lists (StationService.InvalidateBinNodes)", got)
	}
}

// TestWatchList_EverySeatIsWatchedWhateverLoaderItsNodeServes: the watch list
// takes a loader's windows only for the loaders Core assigned to this Edge
// (store.DB.LoaderWindowNames), so a seat must be on it as a seat
// (withClaimPlaces). Three seats stand at windows: one of this Edge's loader,
// one of another Edge's, one of a loader no Edge was assigned; each loader has
// a window no seat stands at too. Every seat is watched, and this Edge's
// loader's window is; the two other loaders' bare windows are not, so the
// narrowing is in force and the seats are on the list as seats.
func TestWatchList_EverySeatIsWatchedWhateverLoaderItsNodeServes(t *testing.T) {
	t.Parallel()
	eng := testEngine(t, testEngineDB(t))
	eng.cfg.StationUID = "test.edge"
	eng.stationService.SetEdgeStationUID(eng.cfg.StationID())
	loader := func(key, edge string, windows ...string) protocol.LoaderInfo {
		l := sharedLoaderInfo(windows[0], string(protocol.ClaimRoleConsume), "operator", "PART-WLS", 0, 0)
		l.LoaderKey, l.Name, l.EdgeStationUID = key, key, edge
		l.Positions = nil
		for _, w := range windows {
			l.Positions = append(l.Positions, protocol.LoaderPosition{CoreNodeName: w})
		}
		return l
	}
	for _, p := range []string{"WLS-OWN", "WLS-OTHER", "WLS-NONE"} {
		emptySeat(t, eng, p, "PART-WLS", 30)
	}
	testutil.MustNoErr(t, eng.SetCoreLoaders([]protocol.LoaderInfo{
		loader("loader:own", "test.edge", "WLS-OWN-NODE", "WLS-OWN-WINDOW"),
		loader("loader:other", "other.edge", "WLS-OTHER-NODE", "WLS-OTHER-WINDOW"),
		loader("loader:none", "", "WLS-NONE-NODE", "WLS-NONE-WINDOW"),
	}), "Core's loaders")
	eng.stationService.InvalidateBinNodes()
	got := eng.stationService.WatchedBinNodes()
	for _, name := range []string{"WLS-OWN-NODE", "WLS-OTHER-NODE", "WLS-NONE-NODE", "WLS-OWN-WINDOW"} {
		if !slices.Contains(got, name) {
			t.Errorf("the watch list %v leaves out %s: every seat's node is watched, and this Edge's loader's "+
				"windows (StationService.heldBinNodes)", got, name)
		}
	}
	for _, name := range []string{"WLS-OTHER-WINDOW", "WLS-NONE-WINDOW"} {
		if slices.Contains(got, name) {
			t.Errorf("fixture: the watch list %v names %s, a window of a loader not assigned to this Edge: the "+
				"narrowing is not in force, so this pins nothing", got, name)
		}
	}
}

// TestSeat_ARetireWaitsForTheCart: the claims stop naming a press's back
// position (the style that named it is retired) while a cart stands there.
// The seat stays while the cart is bound; once the cart has left, the next
// derivation retires it.
func TestSeat_ARetireWaitsForTheCart(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	processID, _, fromStyleID, toStyleID := claimOnlyPairedLine(t, db, eng)
	seat, err := db.GetProcessNodeByCoreNodeName("SYN-BACK")
	testutil.MustNoErr(t, err, "the back position's seat")
	bin := int64(9981)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(seat.ID, nil, &bin, 1, 30), "a cart at the back")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, nil), "nothing running")
	testutil.MustNoErr(t, eng.styleService.Delete(toStyleID), "retire one style")
	testutil.MustNoErr(t, eng.styleService.Delete(fromStyleID), "retire the other")

	live := func() bool {
		n, err := db.GetProcessNode(seat.ID)
		testutil.MustNoErr(t, err, "the seat's row")
		return n.DeletedAt == nil
	}
	if !live() {
		t.Fatal("the seat was retired with a cart bound: no claim names it, but the cart stands there")
	}
	testutil.MustNoErr(t, db.ClearProcessNodeActiveBinAndCount(seat.ID), "the cart leaves")
	testutil.MustNoErr(t, eng.stationService.DeriveSeats(processID), "the next derivation")
	if live() {
		t.Error("the seat no claim names outlived its cart: the derivation retires it once nothing is bound")
	}
}

// TestPositionReaders_DoNotListADerivedSeat: the press of claimOnlyPairedLine,
// whose back position is a derived seat. Every reader of positions a page or
// a picker draws from answers as it did before the seat derivation: the
// desktop's node list (GET /api/process-nodes, its "On no screen", the
// curtain and counted cards, the manual-order and production pickers), the
// desktop composer's cell, the counted-at verdicts, the routing set a preset
// is checked against. The board's three reads are
// TestBoard_AClaimOnlyBackPosition's. (The auto-reorder switch counted
// positions until it became the line's setting.)
func TestPositionReaders_DoNotListADerivedSeat(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	processID, _, _, _ := claimOnlyPairedLine(t, db, eng)
	if n, err := db.GetProcessNodeByCoreNodeName("SYN-BACK"); err != nil || !n.Derived {
		t.Fatalf("fixture: SYN-BACK is not a derived seat (%v)", err)
	}
	names := func(nodes []processes.Node) (out []string) {
		for _, n := range nodes {
			out = append(out, n.CoreNodeName)
		}
		return out
	}
	all, err := eng.processService.ListNodes()
	testutil.MustNoErr(t, err, "the node list")
	byProcess, err := eng.processService.ListNodesByProcess(processID)
	testutil.MustNoErr(t, err, "the process's node list")
	composer, err := eng.stationService.ComposerForProcess(processID)
	testutil.MustNoErr(t, err, "the desktop composer")
	var cell []string
	if composer.Cell != nil {
		for _, p := range composer.Cell.Positions {
			cell = append(cell, p.CoreNodeName)
		}
	}
	countables, err := eng.StationCountables(processID)
	testutil.MustNoErr(t, err, "the counted-at verdicts")
	routing, err := processes.RoutingSetNames(db.DB, processID)
	testutil.MustNoErr(t, err, "the routing set")

	got := map[string]string{
		"node list":         strings.Join(names(all), ","),
		"process node list": strings.Join(names(byProcess), ","),
		"desktop cell":      strings.Join(cell, ","),
		"counted-at":        fmt.Sprint(len(countables)),
		"routing set":       fmt.Sprint(routing["SYN-BACK"]),
	}
	want := map[string]string{
		"node list": "SYN-FRONT", "process node list": "SYN-FRONT", "desktop cell": "SYN-FRONT",
		"counted-at": "1", "routing set": "false",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: %s, want %s: a derived seat is no position", k, got[k], w)
		}
	}
}

// TestLooseSave_LeavesADerivedSeat: the press of claimOnlyPairedLine, whose
// back position is a derived seat, then a loose-positions save naming
// nothing. A derived seat is no position on no screen, so the save neither
// lists it nor retires it.
func TestLooseSave_LeavesADerivedSeat(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	processID, _, _, _ := claimOnlyPairedLine(t, db, eng)
	seat, err := db.GetProcessNodeByCoreNodeName("SYN-BACK")
	testutil.MustNoErr(t, err, "the back position's seat")
	if _, err := eng.stationService.SetLoosePositions(processID, nil); err != nil {
		t.Fatalf("the loose save naming nothing: %v", err)
	}
	n, err := db.GetProcessNode(seat.ID)
	testutil.MustNoErr(t, err, "the seat's row")
	if n.DeletedAt != nil {
		t.Error("the loose save retired the back position's derived seat: it was never a position on no screen")
	}
}

// TestLooseSave_AClaimedBackRowOnASwitchedOffLine: as
// TestLooseSave_KeepsAClaimedBackRow, on a line a person switched auto-reorder
// off for. The seat the save keeps is held by the line's switch, the line's
// setting, as every position of the line is: it does not ask for material the
// line was switched off for.
func TestLooseSave_AClaimedBackRowOnASwitchedOffLine(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	processID, _, _, _ := claimOnlyPairedLine(t, db, eng)
	_, err := eng.stationService.SetLoosePositions(processID, []string{"SYN-BACK"})
	testutil.MustNoErr(t, err, "the back position on no screen")
	back, err := db.GetProcessNodeByCoreNodeName("SYN-BACK")
	testutil.MustNoErr(t, err, "the back position's row")
	testutil.MustNoErr(t, processes.FlipAutoReorder(db.DB, processID, false, "SYN-LEAD", "test", time.Now()),
		"the line switched off")

	_, err = eng.stationService.SetLoosePositions(processID, nil)
	testutil.MustNoErr(t, err, "the loose save that leaves it out")

	rt, err := db.GetProcessNodeRuntime(back.ID)
	testutil.MustNoErr(t, err, "the seat's runtime")
	p, err := db.GetProcess(processID)
	testutil.MustNoErr(t, err, "the process")
	armed := &domain.NodeClaim{Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSingleRobot, AutoReorder: true}
	if h := domain.AutoReorderHeld(armed, p.AutoReorderOff(), rt, time.Now()); h.Hold != domain.HoldLineOff ||
		!strings.Contains(h.Sentence, "SYN-LEAD") {
		t.Errorf("the kept seat on a switched-off line is held %q (%q), want the line's switch by SYN-LEAD",
			h.Hold, h.Sentence)
	}
}
