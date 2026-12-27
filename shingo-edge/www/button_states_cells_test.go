package www

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// button_states_cells_test.go: the table of what a person sees of every button on
// a bin or a node, one test a button, after the plant they are pressed in
// (buttonRow.inEachState has what a cell says and how it is read). A failing cell
// prints itself as it now is, in the table's own form.

// The nodes of the one station, and the places behind them.
const (
	bsTakes   = "SYN-TAKES"      // a line that takes parts
	bsMakes   = "SYN-MAKES"      // a line that makes them
	bsOutside = "SYN-MAKES-OUT"  // the position outside it, on no screen
	bsLoad    = "SYN-LOAD"       // a loader's window
	bsHome    = "SYN-HOME"       // a loader's home, with a buffer for partials
	bsUnload  = "SYN-UNLOAD"     // an unloader's window
	bsSpot    = "SYN-SPOT"       // the quality hold's one spot
	bsGoods   = "SYN-GOODS"      // where the line's bins go
	bsHold    = "SYN-HOLD"       // the quality hold, a group
	bsBuffer  = "SYN-BUFFER"     // the home's buffer
	bsMarket  = "SYN-MARKET"     // where parts come from
	bsEmpties = "SYN-EMPTIES"    // where empties come from and go
	bsRunning = "SYN-STYLE"      // the running style
	bsNext    = "SYN-STYLE-NEXT" // the one after it
)

var bsNodes = []string{bsTakes, bsMakes, bsOutside, bsLoad, bsHome, bsUnload, bsSpot, bsGoods}

// bsClaims is the two styles at the two lines: the next one runs other parts at
// both, so a changeover has work at each.
var bsClaims = []struct {
	style string
	processes.NodeClaimInput
}{
	{bsRunning, processes.NodeClaimInput{CoreNodeName: bsTakes, Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSingleRobot,
		PayloadCode: "SYN-A", UOPCapacity: 40, InboundSource: bsMarket, OutboundDestination: bsEmpties}},
	{bsRunning, processes.NodeClaimInput{CoreNodeName: bsMakes, Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
		PayloadCode: "SYN-M", UOPCapacity: 30, InboundSource: bsEmpties, OutboundDestination: bsGoods,
		PairedCoreNode: bsOutside, ContainmentDestination: bsHold}},
	{bsNext, processes.NodeClaimInput{CoreNodeName: bsTakes, Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSingleRobot,
		PayloadCode: "SYN-B", UOPCapacity: 40, InboundSource: bsMarket, OutboundDestination: bsEmpties}},
	{bsNext, processes.NodeClaimInput{CoreNodeName: bsMakes, Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
		PayloadCode: "SYN-N", UOPCapacity: 30, InboundSource: bsEmpties, OutboundDestination: bsGoods, PairedCoreNode: bsOutside}},
}

// What Core sends of its own: its nodes, its loaders, the bins each part rides
// and its catalog.
var (
	bsCoreNodes = []protocol.NodeInfo{{Name: bsTakes}, {Name: bsMakes}, {Name: bsOutside}, {Name: bsLoad}, {Name: bsHome}, {Name: bsUnload},
		{Name: bsHold, NodeType: "NGRP"}, {Name: bsHold + "." + bsSpot}, {Name: bsGoods}, {Name: bsBuffer},
		{Name: bsMarket, NodeType: "NGRP"}, {Name: bsEmpties, NodeType: "NGRP"}}
	bsLoaders = []protocol.LoaderInfo{
		{Name: "SYN-LOADER", LoaderKey: "loader:1", Role: "produce", Layout: protocol.LoaderLayoutSharedWindow, Replenishment: protocol.LoaderReplenishmentOperator,
			InboundSource: bsEmpties, OutboundDest: bsMarket, Positions: []protocol.LoaderPosition{{CoreNodeName: bsLoad}},
			Payloads: []protocol.LoaderPayloadInfo{{PayloadCode: "SYN-A"}}},
		{Name: "SYN-HOMES", LoaderKey: "loader:2", Role: "produce", Layout: protocol.LoaderLayoutDedicatedPositions, Replenishment: protocol.LoaderReplenishmentOperator,
			InboundSource: bsEmpties, Positions: []protocol.LoaderPosition{{CoreNodeName: bsHome, PayloadCode: "SYN-B", HomeKind: protocol.LoaderHomeKindHome},
				{CoreNodeName: bsBuffer, HomeKind: protocol.LoaderHomeKindBuffer}}},
		{Name: "SYN-UNLOADER", LoaderKey: "loader:3", Role: "consume", Layout: protocol.LoaderLayoutSharedWindow, Replenishment: protocol.LoaderReplenishmentOperator,
			InboundSource: bsGoods, OutboundDest: bsEmpties, Positions: []protocol.LoaderPosition{{CoreNodeName: bsUnload}},
			Payloads: []protocol.LoaderPayloadInfo{{PayloadCode: "SYN-M"}}},
	}
	bsRides = []protocol.PayloadBinTypeInfo{{PayloadCode: "SYN-A", BinTypeCode: "SYN-TOTE"}, {PayloadCode: "SYN-B", BinTypeCode: "SYN-TOTE"},
		{PayloadCode: "SYN-M", BinTypeCode: "SYN-CART"}, {PayloadCode: "SYN-N", BinTypeCode: "SYN-CART"}}
	bsCatalog = []protocol.CatalogPayloadInfo{bsPart(1, "SYN-A", 40), bsPart(2, "SYN-B", 40), bsPart(3, "SYN-M", 30), bsPart(4, "SYN-N", 30)}
)

func bsPart(id int64, code string, capacity int) protocol.CatalogPayloadInfo {
	return protocol.CatalogPayloadInfo{ID: id, Name: code, Code: code, UOPCapacity: capacity,
		Manifest: []protocol.ManifestItem{{PartNumber: code + "-PART", PartsPerCycle: 1}}}
}

// The bodies the page sends with a RELEASE and with a START.
var (
	bsRelease = map[string]any{"called_by": "SYN-OPERATOR", "disposition": "capture_lineside"}
	bsStart   = map[string]any{"to_style_id": bsNext, "called_by": "SYN-OPERATOR"}
)

const bsStartDoor = "/api/processes/{process}/changeover/start"

// bsHeldAt is when the bin at the hold spot was put on hold.
var bsHeldAt = time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)

// bsBin is a bin at a node, on its fifth load: full of part, or an empty.
func bsBin(node string, id int64, part string) protocol.NodeBinsRow {
	b := protocol.NodeBinsRow{Node: node, BinID: id, BinLabel: "BIN-" + itoa(id), BinTypeCode: "SYN-TOTE", PayloadCode: part, Epoch: 5}
	if part != "" {
		b.Stocked, b.ManifestConfirmed, b.UOPCapacity = true, true, 40
	}
	return b
}

// bsPartial is bsBin with part of its load gone, and bsHeldFor that partial in a
// place that keeps it for a line.
func bsPartial(node string, id int64, part string) protocol.NodeBinsRow {
	b := bsBin(node, id, part)
	b.Partial = true
	return b
}

func bsHeldFor(b protocol.NodeBinsRow, line string) protocol.NodeBinsRow {
	b.HeldSince, b.HeldFor, b.HeldUOP = bsHeldAt.Format(time.RFC3339), line, 12
	return b
}

// bsCart is a cart of totes at the line that makes parts, or outside it.
func bsCart(node string, id int64, totes int) protocol.NodeBinsRow {
	b, layer := bsBin(node, id, ""), 8
	b.BinTypeCode, b.TotesPerLayer, b.TotesOnCart = "SYN-CART", &layer, &totes
	return b
}

// bsMade is Core making orders, first SYN-ORDER-1, and telling the station of
// them; bsTrip is one.
func bsMade(orders ...protocol.OrderProjection) func(*buttonRig) {
	return func(r *buttonRig) {
		for i, o := range orders {
			o.OrderUUID, o.Status, o.Version = "SYN-ORDER-"+itoa(int64(i+1)), string(protocol.StatusQueued), 1
			if _, err := r.eng.ApplyOrderProjection(o); err != nil {
				r.t.Errorf("an order Core made: %v", err)
			}
		}
	}
}

func bsTrip(kind protocol.OrderType, from, to, part string) protocol.OrderProjection {
	return protocol.OrderProjection{OrderType: kind, SourceNode: from, DeliveryNode: to, PayloadCode: part,
		RetrieveEmpty: kind == protocol.OrderTypeRetrieve && part == ""}
}

// buttonSigns is the station's sign in the three states of its link. The one
// that restarted names the time of the bins and the catalog it read back, which
// are seconds old here.
var buttonSigns = map[string]string{
	"Core answering":           "Live",
	"Core silent":              "Core has not answered",
	"restarted with Core away": "Core has not answered · bins as of HH:MM · Catalog as of HH:MM",
}

func TestButtonStates_Load(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "LOAD", at: bsLoad, panel: "SYN-A TAP TO LOAD",
		bins: []protocol.NodeBinsRow{bsBin(bsLoad, 71, "")},
		door: "load-bin", body: map[string]any{"bin_id": 71, "epoch": 5, "payload_code": "SYN-A", "uop_count": 40},
		core: protocol.AskBinLoad,
		yes:  protocol.BinLoadResponse{BinID: 71, DeltaEpoch: 6, UOPRemaining: 40, PayloadCode: "SYN-A", SentOrder: "SYN-ORDER-1"},
		then: []protocol.NodeBinsRow{bsBin(bsLoad, 71, "SYN-A")},
		does: bsMade(bsTrip(protocol.OrderTypeMove, bsLoad, bsMarket, "SYN-A")),
		answering: buttonCell{
			offered: "SYN-A TAP TO LOAD",
			answer:  "200",
			shows:   "SYN-A · In queue | offers CLEAR BIN, NO PARTS AVAILABLE",
		},
		silent: buttonCell{
			offered: "SYN-A TAP TO LOAD",
			answer:  "202 notice: LOAD sent, waiting for Core since HH:MM",
			shows:   "EMPTY · LOAD sent, waiting for Core since HH:MM | offers SYN-A TAP TO LOAD, NO PARTS AVAILABLE",
		},
		restarted: buttonCell{
			offered: "SYN-A TAP TO LOAD",
			answer:  "202 notice: LOAD sent, waiting for Core since HH:MM",
			shows:   "EMPTY · LOAD sent, waiting for Core since HH:MM | offers SYN-A TAP TO LOAD, NO PARTS AVAILABLE",
		},
		refused: buttonCell{
			offered: "SYN-A TAP TO LOAD",
			answer:  "400 error: load bin: Core's reason",
			shows:   "EMPTY · Tap to load (blue) · LOAD at HH:MM on bin BIN-71 refused: Core's reason (amber) | offers SYN-A TAP TO LOAD, NO PARTS AVAILABLE",
		},
		refusedLate: buttonCell{
			offered: "SYN-A TAP TO LOAD",
			answer:  "202 notice: LOAD sent, waiting for Core since HH:MM",
			shows:   "EMPTY · Tap to load (blue) · LOAD at HH:MM on bin BIN-71 refused: Core's reason (amber) | offers SYN-A TAP TO LOAD, NO PARTS AVAILABLE",
		},
		changed: buttonCell{
			offered: "SYN-A TAP TO LOAD",
			answer:  "400 error: load bin: the bin changed since you looked",
			shows:   "EMPTY · Tap to load (blue) · LOAD at HH:MM on bin BIN-71 refused: the bin changed since you looked (amber) | offers SYN-A TAP TO LOAD, NO PARTS AVAILABLE",
		},
		failed: buttonCell{offered: "SYN-A TAP TO LOAD", answer: "400 error: load bin: Core could not read SYN-LOAD. Press again.", shows: "EMPTY · Tap to load (blue) · LOAD at HH:MM on bin BIN-71: Core could not read SYN-LOAD. Press again. (amber) | offers SYN-A TAP TO LOAD, NO PARTS AVAILABLE"},
	}.inEachState(t, together)
}

func TestButtonStates_ReplacePartial(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "REPLACE PARTIAL", at: bsHome, panel: "REPLACE PARTIAL",
		bins:   []protocol.NodeBinsRow{bsPartial(bsHome, 72, "SYN-B")},
		counts: map[string]int{bsHome: 12},
		door:   "load-bin", body: map[string]any{"bin_id": 72, "epoch": 5, "payload_code": "SYN-B", "uop_count": 40},
		core: protocol.AskBinLoad,
		yes:  protocol.BinLoadResponse{BinID: 72, DeltaEpoch: 6, UOPRemaining: 40, PayloadCode: "SYN-B", NoTrip: protocol.NoTripHome},
		then: []protocol.NodeBinsRow{bsBin(bsHome, 72, "SYN-B")},
		answering: buttonCell{
			offered: "REPLACE PARTIAL",
			answer:  "200",
			shows:   "SYN-B | offers CLEAR BIN, NO PARTS AVAILABLE",
		},
		silent: buttonCell{
			offered: "REPLACE PARTIAL",
			answer:  "202 notice: REPLACE PARTIAL sent, waiting for Core since HH:MM",
			shows:   "SYN-B · REPLACE PARTIAL sent, waiting for Core since HH:MM | offers REPLACE PARTIAL, CLEAR BIN, NO PARTS AVAILABLE",
		},
		restarted: buttonCell{
			offered: "REPLACE PARTIAL",
			answer:  "202 notice: REPLACE PARTIAL sent, waiting for Core since HH:MM",
			shows:   "SYN-B · REPLACE PARTIAL sent, waiting for Core since HH:MM | offers REPLACE PARTIAL, CLEAR BIN, NO PARTS AVAILABLE",
		},
		refused: buttonCell{
			offered: "REPLACE PARTIAL",
			answer:  "400 error: load bin: Core's reason",
			shows:   "SYN-B · REPLACE PARTIAL at HH:MM on bin BIN-72 refused: Core's reason (amber) | offers REPLACE PARTIAL, CLEAR BIN, NO PARTS AVAILABLE",
		},
		refusedLate: buttonCell{
			offered: "REPLACE PARTIAL",
			answer:  "202 notice: REPLACE PARTIAL sent, waiting for Core since HH:MM",
			shows:   "SYN-B · REPLACE PARTIAL at HH:MM on bin BIN-72 refused: Core's reason (amber) | offers REPLACE PARTIAL, CLEAR BIN, NO PARTS AVAILABLE",
		},
		changed: buttonCell{
			offered: "REPLACE PARTIAL",
			answer:  "400 error: load bin: the bin changed since you looked",
			shows:   "SYN-B · LOAD at HH:MM on bin BIN-72 refused: the bin changed since you looked (amber) | offers REPLACE PARTIAL, CLEAR BIN, NO PARTS AVAILABLE",
		},
		failed: buttonCell{offered: "REPLACE PARTIAL", answer: "400 error: load bin: Core could not read SYN-HOME. Press again.", shows: "SYN-B · REPLACE PARTIAL at HH:MM on bin BIN-72: Core could not read SYN-HOME. Press again. (amber) | offers REPLACE PARTIAL, CLEAR BIN, NO PARTS AVAILABLE"},
	}.inEachState(t, together)
}

func TestButtonStates_BringPartialHome(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "BRING PARTIAL HOME", at: bsHome, panel: "BRING PARTIAL HOME",
		bins:   []protocol.NodeBinsRow{bsBin(bsHome, 72, "SYN-B"), bsHeldFor(bsPartial(bsBuffer, 73, "SYN-B"), "")},
		counts: map[string]int{bsHome: 40},
		door:   "clear-loader-home", body: map[string]any{"bin_id": 72, "epoch": 5},
		core: protocol.AskClearHome,
		yes:  protocol.ClearHomeResponse{Arm: protocol.ClearArmSpot, BinID: 72, DeltaEpoch: 6, ParentUUID: "SYN-ORDER-1"},
		then: []protocol.NodeBinsRow{bsBin(bsHome, 72, "")},
		does: bsMade(bsTrip(protocol.OrderTypeMove, bsHome, bsHome, "SYN-B"),
			bsTrip(protocol.OrderTypeMove, bsHome, bsBuffer, ""), bsTrip(protocol.OrderTypeMove, bsBuffer, bsHome, "SYN-B")),
		answering: buttonCell{
			offered: "BRING PARTIAL HOME",
			answer:  "200 message: Full recorded · Shingo takes the empty to a buffer spot and brings the partial home",
			shows:   "CLEARING · panel: Clearing, Robot on its way for the empty · partial follows | offers NO PARTS AVAILABLE",
		},
		silent: buttonCell{
			offered: "BRING PARTIAL HOME",
			answer:  "202 notice: BRING PARTIAL HOME sent, waiting for Core since HH:MM",
			shows:   "SYN-B · BRING PARTIAL HOME sent, waiting for Core since HH:MM | offers BRING PARTIAL HOME, CLEAR BIN, NO PARTS AVAILABLE",
		},
		restarted: buttonCell{
			offered: "BRING PARTIAL HOME",
			answer:  "202 notice: BRING PARTIAL HOME sent, waiting for Core since HH:MM",
			shows:   "SYN-B · BRING PARTIAL HOME sent, waiting for Core since HH:MM | offers BRING PARTIAL HOME, CLEAR BIN, NO PARTS AVAILABLE",
		},
		refused: buttonCell{
			offered: "BRING PARTIAL HOME",
			answer:  "409 error: Core's reason",
			shows:   "SYN-B · BRING PARTIAL HOME at HH:MM on bin BIN-72 refused: Core's reason (amber) | offers BRING PARTIAL HOME, CLEAR BIN, NO PARTS AVAILABLE",
		},
		refusedLate: buttonCell{
			offered: "BRING PARTIAL HOME",
			answer:  "202 notice: BRING PARTIAL HOME sent, waiting for Core since HH:MM",
			shows:   "SYN-B · BRING PARTIAL HOME at HH:MM on bin BIN-72 refused: Core's reason (amber) | offers BRING PARTIAL HOME, CLEAR BIN, NO PARTS AVAILABLE",
		},
		changed: buttonCell{
			offered: "BRING PARTIAL HOME",
			answer:  "409 error: the bin changed since you looked",
			shows:   "SYN-B · BRING PARTIAL HOME at HH:MM on bin BIN-72 refused: the bin changed since you looked (amber) | offers BRING PARTIAL HOME, CLEAR BIN, NO PARTS AVAILABLE",
		},
		failed: buttonCell{offered: "BRING PARTIAL HOME", answer: "502 error: clear home SYN-HOME: Core could not read SYN-HOME. Press again.", shows: "SYN-B · BRING PARTIAL HOME at HH:MM on bin BIN-72: Core could not read SYN-HOME. Press again. (amber) | offers BRING PARTIAL HOME, CLEAR BIN, NO PARTS AVAILABLE"},
	}.inEachState(t, together)
}

func TestButtonStates_Clear(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "CLEAR", at: bsUnload, panel: "the unload panel",
		bins:   []protocol.NodeBinsRow{bsBin(bsUnload, 74, "SYN-M")},
		counts: map[string]int{bsUnload: 30},
		door:   "clear-bin", body: map[string]any{"bin_id": 74, "epoch": 5},
		core: protocol.AskBinClear,
		yes:  protocol.BinClearResponse{BinID: 74, DeltaEpoch: 6, ClearedUOP: 30, SentOrder: "SYN-ORDER-1"},
		then: []protocol.NodeBinsRow{bsBin(bsUnload, 74, "")},
		does: bsMade(bsTrip(protocol.OrderTypeMove, bsUnload, bsEmpties, "")),
		answering: buttonCell{
			offered: "the unload panel",
			answer:  "200",
			shows:   "EMPTY · In queue | offers the push-empty panel",
		},
		silent: buttonCell{
			offered: "the unload panel",
			answer:  "202 notice: CLEAR sent, waiting for Core since HH:MM",
			shows:   "EMPTY · CLEAR sent, waiting for Core since HH:MM | offers the push-empty panel",
		},
		restarted: buttonCell{
			offered: "the unload panel",
			answer:  "202 notice: CLEAR sent, waiting for Core since HH:MM",
			shows:   "EMPTY · CLEAR sent, waiting for Core since HH:MM | offers the push-empty panel",
		},
		refused: buttonCell{
			offered: "the unload panel",
			answer:  "400 error: clear bin: Core's reason",
			shows:   "SYN-M · Tap to clear (blue) · CLEAR at HH:MM on bin BIN-74 refused: Core's reason (amber) | offers the unload panel",
		},
		refusedLate: buttonCell{
			offered: "the unload panel",
			answer:  "202 notice: CLEAR sent, waiting for Core since HH:MM",
			shows:   "SYN-M · Tap to clear (blue) · CLEAR at HH:MM on bin BIN-74 refused: Core's reason (amber) | offers the unload panel",
		},
		changed: buttonCell{
			offered: "the unload panel",
			answer:  "400 error: clear bin: the bin changed since you looked",
			shows:   "SYN-M · Tap to clear (blue) · CLEAR at HH:MM on bin BIN-74 refused: the bin changed since you looked (amber) | offers the unload panel",
		},
		failed: buttonCell{offered: "the unload panel", answer: "400 error: clear bin: Core could not read SYN-UNLOAD. Press again.", shows: "SYN-M · Tap to clear (blue) · CLEAR at HH:MM on bin BIN-74: Core could not read SYN-UNLOAD. Press again. (amber) | offers the unload panel"},
	}.inEachState(t, together)
}

func TestButtonStates_Unload(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "UNLOAD", at: bsUnload, panel: "the unload-held panel",
		bins:   []protocol.NodeBinsRow{bsHeldFor(bsPartial(bsUnload, 74, "SYN-M"), bsMakes)},
		counts: map[string]int{bsUnload: 12},
		door:   "clear-bin", body: map[string]any{"bin_id": 74, "epoch": 5, "unload": true},
		core: protocol.AskBinClear,
		yes:  protocol.BinClearResponse{BinID: 74, DeltaEpoch: 6, ClearedUOP: 12, SentOrder: "SYN-ORDER-1"},
		then: []protocol.NodeBinsRow{bsBin(bsUnload, 74, "")},
		does: bsMade(bsTrip(protocol.OrderTypeMove, bsUnload, bsEmpties, "")),
		answering: buttonCell{
			offered: "the unload-held panel",
			answer:  "200",
			shows:   "EMPTY · In queue | offers the push-empty panel",
		},
		silent: buttonCell{
			offered: "the unload-held panel",
			answer:  "202 notice: UNLOAD sent, waiting for Core since HH:MM",
			shows:   "EMPTY · UNLOAD sent, waiting for Core since HH:MM | offers the push-empty panel",
		},
		restarted: buttonCell{
			offered: "the unload-held panel",
			answer:  "202 notice: UNLOAD sent, waiting for Core since HH:MM",
			shows:   "EMPTY · UNLOAD sent, waiting for Core since HH:MM | offers the push-empty panel",
		},
		refused: buttonCell{
			offered: "the unload-held panel",
			answer:  "400 error: clear bin: Core's reason",
			shows:   "SYN-M · Partial held · UNLOAD at HH:MM on bin BIN-74 refused: Core's reason (amber) | offers the unload-held panel",
		},
		refusedLate: buttonCell{
			offered: "the unload-held panel",
			answer:  "202 notice: UNLOAD sent, waiting for Core since HH:MM",
			shows:   "SYN-M · Partial held · UNLOAD at HH:MM on bin BIN-74 refused: Core's reason (amber) | offers the unload-held panel",
		},
		changed: buttonCell{
			offered: "the unload-held panel",
			answer:  "400 error: clear bin: the bin changed since you looked",
			shows:   "SYN-M · Partial held · UNLOAD at HH:MM on bin BIN-74 refused: the bin changed since you looked (amber) | offers the unload-held panel",
		},
		failed: buttonCell{offered: "the unload-held panel", answer: "400 error: clear bin: Core could not read SYN-UNLOAD. Press again.", shows: "SYN-M · Partial held · UNLOAD at HH:MM on bin BIN-74: Core could not read SYN-UNLOAD. Press again. (amber) | offers the unload-held panel"},
	}.inEachState(t, together)
}

func TestButtonStates_Count(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "COUNT", at: bsUnload, panel: "the unload-held panel",
		bins:   []protocol.NodeBinsRow{bsHeldFor(bsPartial(bsUnload, 74, "SYN-M"), bsMakes)},
		counts: map[string]int{bsUnload: 12},
		door:   "record-count", body: map[string]any{"bin_id": 74, "epoch": 5, "actual_uop": 15},
		core: protocol.AskBinCount,
		yes:  protocol.BinCountResponse{BinID: 74, DeltaEpoch: 5, UOPRemaining: 15, Expected: 12},
		answering: buttonCell{
			offered: "the unload-held panel",
			answer:  "200",
			shows:   "SYN-M · Partial held | offers the unload-held panel",
		},
		silent: buttonCell{
			offered: "the unload-held panel",
			answer:  "202 notice: COUNT sent, waiting for Core since HH:MM",
			shows:   "SYN-M · COUNT sent, waiting for Core since HH:MM | offers the unload-held panel",
		},
		restarted: buttonCell{
			offered: "the unload-held panel",
			answer:  "202 notice: COUNT sent, waiting for Core since HH:MM",
			shows:   "SYN-M · COUNT sent, waiting for Core since HH:MM | offers the unload-held panel",
		},
		refused: buttonCell{
			offered: "the unload-held panel",
			answer:  "400 error: record count: Core's reason",
			shows:   "SYN-M · Partial held · COUNT at HH:MM on bin BIN-74 refused: Core's reason (amber) | offers the unload-held panel",
		},
		refusedLate: buttonCell{
			offered: "the unload-held panel",
			answer:  "202 notice: COUNT sent, waiting for Core since HH:MM",
			shows:   "SYN-M · Partial held · COUNT at HH:MM on bin BIN-74 refused: Core's reason (amber) | offers the unload-held panel",
		},
		changed: buttonCell{
			offered: "the unload-held panel",
			answer:  "400 error: record count: the bin changed since you looked",
			shows:   "SYN-M · Partial held · COUNT at HH:MM on bin BIN-74 refused: the bin changed since you looked (amber) | offers the unload-held panel",
		},
		failed: buttonCell{offered: "the unload-held panel", answer: "400 error: record count: Core could not read SYN-UNLOAD. Press again.", shows: "SYN-M · Partial held · COUNT at HH:MM on bin BIN-74: Core could not read SYN-UNLOAD. Press again. (amber) | offers the unload-held panel"},
	}.inEachState(t, together)
}

func TestButtonStates_Push(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "PUSH", at: bsLoad, panel: "PUSH",
		bins:   []protocol.NodeBinsRow{bsBin(bsLoad, 71, "SYN-A")},
		counts: map[string]int{bsLoad: 40},
		door:   "push-bin", body: map[string]any{"bin_id": 71, "epoch": 5},
		core: protocol.AskBinPush,
		yes:  protocol.BinPushResponse{SentOrder: "SYN-ORDER-1"},
		does: bsMade(bsTrip(protocol.OrderTypeMove, bsLoad, bsMarket, "SYN-A")),
		answering: buttonCell{
			offered: "PUSH",
			answer:  "200",
			shows:   "SYN-A · In queue | offers CLEAR BIN, NO PARTS AVAILABLE",
		},
		silent: buttonCell{
			offered: "PUSH",
			answer:  "202 notice: PUSH sent, waiting for Core since HH:MM",
			shows:   "SYN-A · PUSH sent, waiting for Core since HH:MM | offers PUSH, CLEAR BIN, NO PARTS AVAILABLE",
		},
		restarted: buttonCell{
			offered: "PUSH",
			answer:  "202 notice: PUSH sent, waiting for Core since HH:MM",
			shows:   "SYN-A · PUSH sent, waiting for Core since HH:MM | offers PUSH, CLEAR BIN, NO PARTS AVAILABLE",
		},
		refused: buttonCell{
			offered: "PUSH",
			answer:  "400 error: push bin: Core's reason",
			shows:   "SYN-A · PUSH at HH:MM on bin BIN-71 refused: Core's reason (amber) | offers PUSH, CLEAR BIN, NO PARTS AVAILABLE",
		},
		refusedLate: buttonCell{
			offered: "PUSH",
			answer:  "202 notice: PUSH sent, waiting for Core since HH:MM",
			shows:   "SYN-A · PUSH at HH:MM on bin BIN-71 refused: Core's reason (amber) | offers PUSH, CLEAR BIN, NO PARTS AVAILABLE",
		},
		changed: buttonCell{
			offered: "PUSH",
			answer:  "400 error: push bin: the bin changed since you looked",
			shows:   "SYN-A · PUSH at HH:MM on bin BIN-71 refused: the bin changed since you looked (amber) | offers PUSH, CLEAR BIN, NO PARTS AVAILABLE",
		},
		failed: buttonCell{offered: "PUSH", answer: "400 error: push bin: Core could not read SYN-LOAD. Press again.", shows: "SYN-A · PUSH at HH:MM on bin BIN-71: Core could not read SYN-LOAD. Press again. (amber) | offers PUSH, CLEAR BIN, NO PARTS AVAILABLE"},
	}.inEachState(t, together)
}

func TestButtonStates_PushEmpty(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "PUSH EMPTY", at: bsUnload, panel: "the push-empty panel",
		bins: []protocol.NodeBinsRow{bsBin(bsUnload, 74, "")},
		door: "push-bin", body: map[string]any{"bin_id": 74, "epoch": 5},
		core: protocol.AskBinPush,
		yes:  protocol.BinPushResponse{SentOrder: "SYN-ORDER-1"},
		does: bsMade(bsTrip(protocol.OrderTypeMove, bsUnload, bsEmpties, "")),
		answering: buttonCell{
			offered: "the push-empty panel",
			answer:  "200",
			shows:   "EMPTY · In queue | offers the push-empty panel",
		},
		silent: buttonCell{
			offered: "the push-empty panel",
			answer:  "202 notice: PUSH sent, waiting for Core since HH:MM",
			shows:   "EMPTY · PUSH sent, waiting for Core since HH:MM | offers the push-empty panel",
		},
		restarted: buttonCell{
			offered: "the push-empty panel",
			answer:  "202 notice: PUSH sent, waiting for Core since HH:MM",
			shows:   "EMPTY · PUSH sent, waiting for Core since HH:MM | offers the push-empty panel",
		},
		refused: buttonCell{
			offered: "the push-empty panel",
			answer:  "400 error: push bin: Core's reason",
			shows:   "EMPTY · Tap to push empty (blue) · PUSH at HH:MM on bin BIN-74 refused: Core's reason (amber) | offers the push-empty panel",
		},
		refusedLate: buttonCell{
			offered: "the push-empty panel",
			answer:  "202 notice: PUSH sent, waiting for Core since HH:MM",
			shows:   "EMPTY · Tap to push empty (blue) · PUSH at HH:MM on bin BIN-74 refused: Core's reason (amber) | offers the push-empty panel",
		},
		changed: buttonCell{
			offered: "the push-empty panel",
			answer:  "400 error: push bin: the bin changed since you looked",
			shows:   "EMPTY · Tap to push empty (blue) · PUSH at HH:MM on bin BIN-74 refused: the bin changed since you looked (amber) | offers the push-empty panel",
		},
		failed: buttonCell{offered: "the push-empty panel", answer: "400 error: push bin: Core could not read SYN-UNLOAD. Press again.", shows: "EMPTY · Tap to push empty (blue) · PUSH at HH:MM on bin BIN-74: Core could not read SYN-UNLOAD. Press again. (amber) | offers the push-empty panel"},
	}.inEachState(t, together)
}

func TestButtonStates_LoaderRequestEmpty(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "REQUEST EMPTY at a loader", at: bsLoad, panel: "SYN-A TAP TO REQUEST EMPTY",
		door: "request-empty", body: map[string]any{"payload_code": "SYN-A", "seen": []any{}},
		core: protocol.AskLoaderRetrieve,
		yes:  protocol.LoaderRetrieveResponse{Want: 1, Created: []string{"SYN-ORDER-1"}},
		does: bsMade(bsTrip(protocol.OrderTypeRetrieve, bsEmpties, bsLoad, "")),
		answering: buttonCell{
			offered: "SYN-A TAP TO REQUEST EMPTY",
			answer:  "200",
			shows:   "NO BIN · In queue | offers NO PARTS AVAILABLE",
		},
		silent: buttonCell{
			offered: "SYN-A TAP TO REQUEST EMPTY",
			answer:  "202 notice: REQUEST EMPTY SYN-A sent, waiting for Core since HH:MM",
			shows:   "NO BIN · REQUEST EMPTY SYN-A sent, waiting for Core since HH:MM | offers SYN-A TAP TO REQUEST EMPTY, NO PARTS AVAILABLE",
		},
		restarted: buttonCell{
			offered: "SYN-A TAP TO REQUEST EMPTY",
			answer:  "202 notice: REQUEST EMPTY SYN-A sent, waiting for Core since HH:MM",
			shows:   "NO BIN · REQUEST EMPTY SYN-A sent, waiting for Core since HH:MM | offers SYN-A TAP TO REQUEST EMPTY, NO PARTS AVAILABLE",
		},
		refused: buttonCell{
			offered: "SYN-A TAP TO REQUEST EMPTY",
			answer:  "400 error: node SYN-LOAD: request empty: Core's reason",
			shows:   "NO BIN · REQUEST EMPTY SYN-A at HH:MM refused: Core's reason (amber) | offers SYN-A TAP TO REQUEST EMPTY, NO PARTS AVAILABLE",
		},
		refusedLate: buttonCell{
			offered: "SYN-A TAP TO REQUEST EMPTY",
			answer:  "202 notice: REQUEST EMPTY SYN-A sent, waiting for Core since HH:MM",
			shows:   "NO BIN · REQUEST EMPTY SYN-A at HH:MM refused: Core's reason (amber) | offers SYN-A TAP TO REQUEST EMPTY, NO PARTS AVAILABLE",
		},
		failed: buttonCell{offered: "SYN-A TAP TO REQUEST EMPTY", answer: "400 error: node SYN-LOAD: request empty: Core could not read the loader's setup. Press again.", shows: "NO BIN · REQUEST EMPTY SYN-A at HH:MM: Core could not read the loader's setup. Press again. (amber) | offers SYN-A TAP TO REQUEST EMPTY, NO PARTS AVAILABLE"},
	}.inEachState(t, together)
}

func TestButtonStates_LoaderRequestFull(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "REQUEST FULL", at: bsUnload, panel: "SYN-M TAP TO REQUEST FULL",
		door: "request-full", body: map[string]any{"payload_code": "SYN-M", "seen": []any{}},
		core: protocol.AskLoaderRetrieve,
		yes:  protocol.LoaderRetrieveResponse{Want: 1, Created: []string{"SYN-ORDER-1"}},
		does: bsMade(bsTrip(protocol.OrderTypeRetrieve, bsGoods, bsUnload, "SYN-M")),
		answering: buttonCell{
			offered: "SYN-M TAP TO REQUEST FULL",
			answer:  "200",
			shows:   "NO BIN · In queue | offers NO PARTS AVAILABLE",
		},
		silent: buttonCell{
			offered: "SYN-M TAP TO REQUEST FULL",
			answer:  "202 notice: REQUEST FULL SYN-M sent, waiting for Core since HH:MM",
			shows:   "NO BIN · REQUEST FULL SYN-M sent, waiting for Core since HH:MM | offers SYN-M TAP TO REQUEST FULL, NO PARTS AVAILABLE",
		},
		restarted: buttonCell{
			offered: "SYN-M TAP TO REQUEST FULL",
			answer:  "202 notice: REQUEST FULL SYN-M sent, waiting for Core since HH:MM",
			shows:   "NO BIN · REQUEST FULL SYN-M sent, waiting for Core since HH:MM | offers SYN-M TAP TO REQUEST FULL, NO PARTS AVAILABLE",
		},
		refused: buttonCell{
			offered: "SYN-M TAP TO REQUEST FULL",
			answer:  "400 error: node SYN-UNLOAD: request full: Core's reason",
			shows:   "NO BIN · REQUEST FULL SYN-M at HH:MM refused: Core's reason (amber) | offers SYN-M TAP TO REQUEST FULL, NO PARTS AVAILABLE",
		},
		refusedLate: buttonCell{
			offered: "SYN-M TAP TO REQUEST FULL",
			answer:  "202 notice: REQUEST FULL SYN-M sent, waiting for Core since HH:MM",
			shows:   "NO BIN · REQUEST FULL SYN-M at HH:MM refused: Core's reason (amber) | offers SYN-M TAP TO REQUEST FULL, NO PARTS AVAILABLE",
		},
		failed: buttonCell{offered: "SYN-M TAP TO REQUEST FULL", answer: "400 error: node SYN-UNLOAD: request full: Core could not read the loader's setup. Press again.", shows: "NO BIN · REQUEST FULL SYN-M at HH:MM: Core could not read the loader's setup. Press again. (amber) | offers SYN-M TAP TO REQUEST FULL, NO PARTS AVAILABLE"},
	}.inEachState(t, together)
}

func TestButtonStates_RequestMaterial(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "REQUEST MATERIAL", at: bsTakes, panel: "REQUEST MATERIAL",
		bins:   []protocol.NodeBinsRow{bsBin(bsTakes, 75, "SYN-A")},
		counts: map[string]int{bsTakes: 5},
		door:   "request",
		core:   protocol.TypeComplexOrderRequest,
		answering: buttonCell{
			offered: "REQUEST MATERIAL",
			answer:  "200",
			shows:   "5 / 40 · In queue | offers IN QUEUE (grey)",
		},
		silent: buttonCell{
			offered: "REQUEST MATERIAL",
			answer:  "200",
			shows:   "5 / 40 · Request sent | offers REQUEST SENT (grey), CANCEL",
		},
		restarted: buttonCell{
			offered: "REQUEST MATERIAL",
			answer:  "200",
			shows:   "5 / 40 · Request sent | offers REQUEST SENT (grey), CANCEL",
		},
		refused: buttonCell{
			offered: "REQUEST MATERIAL",
			answer:  "200",
			shows:   "5 / 40 · Request refused: Core's reason (amber) | offers REQUEST MATERIAL",
		},
		refusedLate: buttonCell{
			offered: "REQUEST MATERIAL",
			answer:  "200",
			shows:   "5 / 40 · Request refused: Core's reason (amber) | offers REQUEST MATERIAL",
		},
	}.inEachState(t, together)
}

func TestButtonStates_CancelRequest(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "CANCEL of a request", at: bsTakes, panel: "CANCEL",
		bins:   []protocol.NodeBinsRow{bsBin(bsTakes, 75, "SYN-A")},
		counts: map[string]int{bsTakes: 5},
		before: func(r *buttonRig) { r.tapped(bsTakes, "request", nil, false) },
		door:   "request/cancel",
		core:   protocol.TypeOrderCancel,
		answering: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
		silent: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
		restarted: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
		refused: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
		refusedLate: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
	}.inEachState(t, together)
}

func TestButtonStates_CancelHalfTakenSwap(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "CANCEL of a swap Core has half of", at: bsMakes, panel: "CANCEL",
		bins:   []protocol.NodeBinsRow{bsBin(bsMakes, 76, "SYN-M"), bsBin(bsOutside, 77, "")},
		counts: map[string]int{bsMakes: 30},
		before: func(r *buttonRig) { r.tapped(bsMakes, "finalize", nil, false); r.takesOne() },
		door:   "request/cancel",
		core:   protocol.TypeOrderCancel,
		answering: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "30 / 30 | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
		silent: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "30 / 30 · Cancel sent | offers CANCEL SENT (grey), SEND TO QUALITY HOLD",
		},
		restarted: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "30 / 30 · Cancel sent | offers CANCEL SENT (grey), SEND TO QUALITY HOLD",
		},
		refused: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "30 / 30 · Not cancelled · panel: Not cancelled, Core's reason | offers ROBOT IN TRANSIT (grey), SEND TO QUALITY HOLD",
		},
		refusedLate: buttonCell{
			offered: "CANCEL",
			answer:  "200",
			shows:   "30 / 30 · Not cancelled · panel: Not cancelled, Core's reason | offers ROBOT IN TRANSIT (grey), SEND TO QUALITY HOLD",
		},
	}.inEachState(t, together)
}

func TestButtonStates_ReleaseOne(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "RELEASE of one robot", at: bsTakes, panel: "RELEASE",
		bins:   []protocol.NodeBinsRow{bsBin(bsTakes, 75, "SYN-A")},
		counts: map[string]int{bsTakes: 5},
		before: func(r *buttonRig) { r.tapped(bsTakes, "request", nil, true); r.robotsWait() },
		door:   "/api/orders/1/release", body: bsRelease,
		core: protocol.TypeOrderRelease,
		answering: buttonCell{
			offered: "RELEASE",
			answer:  "200",
			shows:   "0 / 40 · Robot on its way | offers ROBOT IN TRANSIT (grey)",
		},
		silent: buttonCell{
			offered: "RELEASE",
			answer:  "400 notice: waiting for Core",
			shows:   "5 / 40 · Tap to release (blue) · RELEASE held: waiting for Core | offers RELEASE",
		},
		restarted: buttonCell{
			offered: "RELEASE",
			answer:  "400 notice: waiting for Core",
			shows:   "5 / 40 · Tap to release (blue) · RELEASE held: waiting for Core | offers RELEASE",
		},
		refused: buttonCell{
			offered: "RELEASE",
			answer:  "200",
			shows:   "5 / 40 · Tap to release (blue) · RELEASE refused: Core's reason (amber) | offers RELEASE",
		},
		refusedLate: buttonCell{
			offered: "RELEASE",
			answer:  "200",
			shows:   "5 / 40 · Tap to release (blue) · RELEASE refused: Core's reason (amber) | offers RELEASE",
		},
	}.inEachState(t, together)
}

func TestButtonStates_RequestSwap(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "REQUEST SWAP", at: bsMakes, panel: "REQUEST SWAP",
		bins:   []protocol.NodeBinsRow{bsBin(bsMakes, 76, "SYN-M"), bsBin(bsOutside, 77, "")},
		counts: map[string]int{bsMakes: 30},
		door:   "finalize",
		core:   protocol.TypeComplexOrderRequest,
		answering: buttonCell{
			offered: "REQUEST SWAP",
			answer:  "200",
			shows:   "30 / 30 · In queue | offers IN QUEUE (grey), SEND TO QUALITY HOLD",
		},
		silent: buttonCell{
			offered: "REQUEST SWAP",
			answer:  "200",
			shows:   "30 / 30 · Request sent | offers REQUEST SENT (grey), CANCEL, SEND TO QUALITY HOLD",
		},
		restarted: buttonCell{
			offered: "REQUEST SWAP",
			answer:  "200",
			shows:   "30 / 30 · Request sent | offers REQUEST SENT (grey), CANCEL, SEND TO QUALITY HOLD",
		},
		refused: buttonCell{
			offered: "REQUEST SWAP",
			answer:  "200",
			shows:   "30 / 30 · Request refused: Core's reason (amber) | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
		refusedLate: buttonCell{
			offered: "REQUEST SWAP",
			answer:  "200",
			shows:   "30 / 30 · Request refused: Core's reason (amber) | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
	}.inEachState(t, together)
}

func TestButtonStates_ReleasePair(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "RELEASE of a pair", at: bsMakes, panel: "RELEASE",
		bins:   []protocol.NodeBinsRow{bsBin(bsMakes, 76, "SYN-M"), bsBin(bsOutside, 77, "")},
		counts: map[string]int{bsMakes: 30},
		before: func(r *buttonRig) { r.tapped(bsMakes, "finalize", nil, true); r.robotsWait() },
		door:   "release-staged", body: bsRelease,
		core: protocol.TypeOrderRelease,
		answering: buttonCell{
			offered: "RELEASE",
			answer:  "200",
			shows:   "NO BIN · Robot on its way | offers ROBOTS COMING (grey), SEND TO QUALITY HOLD",
		},
		silent: buttonCell{
			offered: "RELEASE",
			answer:  "400 notice: waiting for Core",
			shows:   "NO BIN · Tap to release (blue) · RELEASE held: waiting for Core | offers RELEASE, SEND TO QUALITY HOLD",
		},
		restarted: buttonCell{
			offered: "RELEASE",
			answer:  "400 notice: waiting for Core",
			shows:   "NO BIN · Tap to release (blue) · RELEASE held: waiting for Core | offers RELEASE, SEND TO QUALITY HOLD",
		},
		refused: buttonCell{
			offered: "RELEASE",
			answer:  "200",
			shows:   "NO BIN · Tap to release (blue) · RELEASE refused: Core's reason (amber) | offers RELEASE, SEND TO QUALITY HOLD",
		},
		refusedLate: buttonCell{
			offered: "RELEASE",
			answer:  "200",
			shows:   "NO BIN · Tap to release (blue) · RELEASE refused: Core's reason (amber) | offers RELEASE, SEND TO QUALITY HOLD",
		},
	}.inEachState(t, together)
}

func TestButtonStates_LineRequestEmpty(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "REQUEST EMPTY at a line", at: bsMakes, panel: "REQUEST EMPTY",
		door: "request-empty", body: map[string]any{"payload_code": "SYN-M", "seen": []any{}},
		core: protocol.TypeComplexOrderRequest,
		answering: buttonCell{
			offered: "REQUEST EMPTY",
			answer:  "200",
			shows:   "NO BIN · In queue | offers IN QUEUE (grey)",
		},
		silent: buttonCell{
			offered: "REQUEST EMPTY",
			answer:  "200",
			shows:   "NO BIN · Request sent | offers REQUEST SENT (grey), CANCEL",
		},
		restarted: buttonCell{
			offered: "REQUEST EMPTY",
			answer:  "200",
			shows:   "NO BIN · Request sent | offers REQUEST SENT (grey), CANCEL",
		},
		refused: buttonCell{
			offered: "REQUEST EMPTY",
			answer:  "200",
			shows:   "NO BIN · Tap to request (blue) · Request refused: Core's reason (amber) | offers REQUEST EMPTY",
		},
		refusedLate: buttonCell{
			offered: "REQUEST EMPTY",
			answer:  "200",
			shows:   "NO BIN · Tap to request (blue) · Request refused: Core's reason (amber) | offers REQUEST EMPTY",
		},
	}.inEachState(t, together)
}

func TestButtonStates_Confirm(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "CONFIRM", at: bsTakes, panel: "CONFIRM",
		bins:   []protocol.NodeBinsRow{bsBin(bsTakes, 75, "SYN-A")},
		counts: map[string]int{bsTakes: 5},
		before: func(r *buttonRig) { r.tapped(bsTakes, "request", nil, true); r.robotsBring() },
		door:   "/api/confirm-delivery/1",
		answering: buttonCell{
			offered: "CONFIRM",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
		silent: buttonCell{
			offered: "CONFIRM",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
		restarted: buttonCell{
			offered: "CONFIRM",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
		refused: buttonCell{
			offered: "CONFIRM",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
		refusedLate: buttonCell{
			offered: "CONFIRM",
			answer:  "200",
			shows:   "5 / 40 | offers REQUEST MATERIAL",
		},
	}.inEachState(t, together)
}

func TestButtonStates_NoParts(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "NO PARTS AVAILABLE", at: bsLoad, panel: "NO PARTS AVAILABLE",
		bins: []protocol.NodeBinsRow{bsBin(bsLoad, 71, "")},
		door: "supply-refusal", body: map[string]any{"payload_code": "SYN-A", "refused_by": "SYN-OPERATOR"},
		answering: buttonCell{
			offered: "NO PARTS AVAILABLE",
			answer:  "200",
			shows:   "EMPTY · Tap to load (blue) | offers SYN-A TAP TO LOAD, UNDO",
		},
		silent: buttonCell{
			offered: "NO PARTS AVAILABLE",
			answer:  "200",
			shows:   "EMPTY · Tap to load (blue) | offers SYN-A TAP TO LOAD, UNDO",
		},
		restarted: buttonCell{
			offered: "NO PARTS AVAILABLE",
			answer:  "200",
			shows:   "EMPTY · Tap to load (blue) | offers SYN-A TAP TO LOAD, UNDO",
		},
		refused: buttonCell{
			offered: "NO PARTS AVAILABLE",
			answer:  "200",
			shows:   "EMPTY · Tap to load (blue) | offers SYN-A TAP TO LOAD, UNDO",
		},
		refusedLate: buttonCell{
			offered: "NO PARTS AVAILABLE",
			answer:  "200",
			shows:   "EMPTY · Tap to load (blue) | offers SYN-A TAP TO LOAD, UNDO",
		},
	}.inEachState(t, together)
}

func TestButtonStates_ReleaseEmpty(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "RELEASE EMPTY", at: bsTakes,
		bins:   []protocol.NodeBinsRow{bsBin(bsTakes, 75, "SYN-A")},
		counts: map[string]int{bsTakes: 5},
		door:   "release-empty", body: map[string]any{"partial_count": 5},
		core: protocol.TypeOrderRequest,
		answering: buttonCell{
			offered: "",
			answer:  "200",
			shows:   "5 / 40 · In queue | offers IN QUEUE (grey)",
		},
		silent: buttonCell{
			offered: "",
			answer:  "200",
			shows:   "5 / 40 · Request sent | offers REQUEST SENT (grey), CANCEL",
		},
		restarted: buttonCell{
			offered: "",
			answer:  "200",
			shows:   "5 / 40 · Request sent | offers REQUEST SENT (grey), CANCEL",
		},
		refused: buttonCell{
			offered: "",
			answer:  "200",
			shows:   "5 / 40 · Request refused: Core's reason (amber) | offers REQUEST MATERIAL",
		},
		refusedLate: buttonCell{
			offered: "",
			answer:  "200",
			shows:   "5 / 40 · Request refused: Core's reason (amber) | offers REQUEST MATERIAL",
		},
	}.inEachState(t, together)
}

// serial: any test's process-node write takes SEND BACK's line off the next poll (NodeGeneration)
func TestButtonStates_SendBack(t *testing.T) {
	buttonRow{
		button: "SEND BACK", at: bsMakes, panel: "SEND BACK",
		bins:   []protocol.NodeBinsRow{bsCart(bsMakes, 76, 0), bsCart(bsOutside, 77, 24)},
		counts: map[string]int{bsMakes: 0},
		door:   "send-back", body: map[string]any{"bin_id": 77, "epoch": 5},
		core: protocol.TypeOrderRequest,
		answering: buttonCell{
			offered: "SEND BACK",
			answer:  "200",
			shows:   "0 / 30 | offers REQUEST EMPTY, CANCEL SEND BACK, SEND TO QUALITY HOLD",
		},
		silent: buttonCell{
			offered: "SEND BACK",
			answer:  "200",
			shows:   "0 / 30 · SEND BACK sent, waiting for Core since HH:MM | offers REQUEST EMPTY, CANCEL SEND BACK, SEND TO QUALITY HOLD",
		},
		restarted: buttonCell{
			offered: "SEND BACK",
			answer:  "200",
			shows:   "0 / 30 · SEND BACK sent, waiting for Core since HH:MM | offers REQUEST EMPTY, CANCEL SEND BACK, SEND TO QUALITY HOLD",
		},
		refused: buttonCell{
			offered: "SEND BACK",
			answer:  "200",
			shows:   "0 / 30 · SEND BACK refused: Core's reason (amber) | offers REQUEST EMPTY, SEND BACK, SEND TO QUALITY HOLD",
		},
		refusedLate: buttonCell{
			offered: "SEND BACK",
			answer:  "200",
			shows:   "0 / 30 · SEND BACK refused: Core's reason (amber) | offers REQUEST EMPTY, SEND BACK, SEND TO QUALITY HOLD",
		},
		changed: buttonCell{
			offered: "SEND BACK",
			answer:  "200",
			shows:   "0 / 30 · SEND BACK refused: the bin changed since you looked (amber) | offers REQUEST EMPTY, SEND BACK, SEND TO QUALITY HOLD",
		},
	}.inEachState(t, alone)
}

// serial: any test's process-node write takes SEND BACK's line off the next poll (NodeGeneration)
func TestButtonStates_CancelSendBack(t *testing.T) {
	buttonRow{
		button: "CANCEL SEND BACK", at: bsMakes, panel: "CANCEL SEND BACK",
		bins:   []protocol.NodeBinsRow{bsCart(bsMakes, 76, 0), bsCart(bsOutside, 77, 24)},
		counts: map[string]int{bsMakes: 0},
		before: func(r *buttonRig) { r.tapped(bsMakes, "send-back", map[string]any{"bin_id": 77, "epoch": 5}, true) },
		door:   "send-back/cancel",
		core:   protocol.TypeOrderCancel,
		answering: buttonCell{
			offered: "CANCEL SEND BACK",
			answer:  "200",
			shows:   "0 / 30 | offers REQUEST EMPTY, SEND BACK, SEND TO QUALITY HOLD",
		},
		silent: buttonCell{
			offered: "CANCEL SEND BACK",
			answer:  "200",
			shows:   "0 / 30 · CANCEL SEND BACK sent, waiting for Core since HH:MM | offers REQUEST EMPTY, CANCEL SEND BACK, SEND TO QUALITY HOLD",
		},
		restarted: buttonCell{
			offered: "CANCEL SEND BACK",
			answer:  "200",
			shows:   "0 / 30 · CANCEL SEND BACK sent, waiting for Core since HH:MM | offers REQUEST EMPTY, CANCEL SEND BACK, SEND TO QUALITY HOLD",
		},
		refused: buttonCell{
			offered: "CANCEL SEND BACK",
			answer:  "200",
			shows:   "0 / 30 · CANCEL SEND BACK refused: Core's reason (amber) | offers REQUEST EMPTY, CANCEL SEND BACK, SEND TO QUALITY HOLD",
		},
		refusedLate: buttonCell{
			offered: "CANCEL SEND BACK",
			answer:  "200",
			shows:   "0 / 30 · CANCEL SEND BACK refused: Core's reason (amber) | offers REQUEST EMPTY, CANCEL SEND BACK, SEND TO QUALITY HOLD",
		},
	}.inEachState(t, alone)
}

func TestButtonStates_QualityHold(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "SEND TO QUALITY HOLD", at: bsMakes, panel: "SEND TO QUALITY HOLD",
		bins:   []protocol.NodeBinsRow{bsBin(bsMakes, 76, "SYN-M")},
		counts: map[string]int{bsMakes: 30},
		door:   "quality-hold", body: map[string]any{"bin_id": 76, "epoch": 5},
		core: protocol.TypeOrderRequest,
		answering: buttonCell{
			offered: "SEND TO QUALITY HOLD",
			answer:  "200",
			shows:   "30 / 30 · In queue | offers IN QUEUE (grey), SEND TO QUALITY HOLD",
		},
		silent: buttonCell{
			offered: "SEND TO QUALITY HOLD",
			answer:  "200",
			shows:   "30 / 30 · QUALITY HOLD sent, waiting for Core since HH:MM | offers REQUEST SENT (grey), CANCEL, SEND TO QUALITY HOLD",
		},
		restarted: buttonCell{
			offered: "SEND TO QUALITY HOLD",
			answer:  "200",
			shows:   "30 / 30 · QUALITY HOLD sent, waiting for Core since HH:MM | offers REQUEST SENT (grey), CANCEL, SEND TO QUALITY HOLD",
		},
		refused: buttonCell{
			offered: "SEND TO QUALITY HOLD",
			answer:  "200",
			shows:   "30 / 30 · QUALITY HOLD refused: Core's reason (amber) | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
		refusedLate: buttonCell{
			offered: "SEND TO QUALITY HOLD",
			answer:  "200",
			shows:   "30 / 30 · QUALITY HOLD refused: Core's reason (amber) | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
		changed: buttonCell{
			offered: "SEND TO QUALITY HOLD",
			answer:  "200",
			shows:   "30 / 30 · QUALITY HOLD refused: the bin changed since you looked (amber) | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
	}.inEachState(t, together)
}

func TestButtonStates_VerifyGood(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "VERIFY GOOD", at: bsSpot, panel: "VERIFY GOOD — RELEASE TO FG",
		bins: []protocol.NodeBinsRow{bsBin(bsSpot, 78, "SYN-M")},
		held: []protocol.ContainmentBin{{Node: bsHold + "." + bsSpot, BinID: 78, Label: "BIN-78", PayloadCode: "SYN-M", Epoch: 5, HoldAt: &bsHeldAt}},
		door: "/api/containment/release", body: map[string]any{"node_name": bsSpot, "bin_id": 78, "epoch": 5, "hold_at": bsHeldAt, "actor": "SYN-OPERATOR"},
		core: protocol.TypeOrderRequest,
		answering: buttonCell{
			offered: "VERIFY GOOD — RELEASE TO FG",
			answer:  "200",
			shows:   "-- · In queue | offers VERIFY GOOD — RELEASE TO FG",
		},
		silent: buttonCell{
			offered: "VERIFY GOOD — RELEASE TO FG",
			answer:  "200",
			shows:   "-- · VERIFY GOOD sent, waiting for Core since HH:MM | offers VERIFY GOOD — RELEASE TO FG | containment page, the spot's BIN-78: VERIFY GOOD sent, waiting for Core since HH:MM",
		},
		restarted: buttonCell{
			offered: "VERIFY GOOD — RELEASE TO FG",
			answer:  "200",
			shows:   "-- · VERIFY GOOD sent, waiting for Core since HH:MM | offers VERIFY GOOD — RELEASE TO FG | containment page, the spot's BIN-78: VERIFY GOOD sent, waiting for Core since HH:MM",
		},
		refused: buttonCell{
			offered: "VERIFY GOOD — RELEASE TO FG",
			answer:  "200",
			shows:   "-- · VERIFY GOOD refused: Core's reason (amber) | offers VERIFY GOOD — RELEASE TO FG | containment page, the spot's BIN-78: VERIFY GOOD refused: Core's reason",
		},
		refusedLate: buttonCell{
			offered: "VERIFY GOOD — RELEASE TO FG",
			answer:  "200",
			shows:   "-- · VERIFY GOOD refused: Core's reason (amber) | offers VERIFY GOOD — RELEASE TO FG | containment page, the spot's BIN-78: VERIFY GOOD refused: Core's reason",
		},
		changed: buttonCell{
			offered: "VERIFY GOOD — RELEASE TO FG",
			answer:  "200",
			shows:   "-- · VERIFY GOOD refused: the bin changed since you looked (amber) | offers VERIFY GOOD — RELEASE TO FG | containment page, the spot's BIN-78: VERIFY GOOD refused: the bin changed since you looked",
		},
	}.inEachState(t, together)
}

func TestButtonStates_Recall(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "RECALL", at: bsGoods,
		bins: []protocol.NodeBinsRow{bsBin(bsGoods, 79, "SYN-M")},
		door: "/api/containment/recall", body: map[string]any{"payload_code": "SYN-M", "actor": "SYN-OPERATOR"},
		core: protocol.TypeOrderRequest,
		answering: buttonCell{
			offered: "",
			answer:  "200 created: 1",
			shows:   "-- · In queue",
		},
		silent: buttonCell{
			offered: "",
			answer:  "200 created: 1",
			shows:   "-- · RECALL sent, waiting for Core since HH:MM | containment page, moves BIN-79: RECALL sent, waiting for Core since HH:MM",
		},
		restarted: buttonCell{
			offered: "",
			answer:  "200 created: 1",
			shows:   "-- · RECALL sent, waiting for Core since HH:MM | containment page, moves BIN-79: RECALL sent, waiting for Core since HH:MM",
		},
		refused: buttonCell{
			offered: "",
			answer:  "200 created: 1",
			shows:   "-- · RECALL refused: Core's reason (amber) | containment page, moves BIN-79: RECALL refused: Core's reason",
		},
		refusedLate: buttonCell{
			offered: "",
			answer:  "200 created: 1",
			shows:   "-- · RECALL refused: Core's reason (amber) | containment page, moves BIN-79: RECALL refused: Core's reason",
		},
	}.inEachState(t, together)
}

func TestButtonStates_Unhold(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "UNHOLD", at: bsSpot,
		bins: []protocol.NodeBinsRow{bsBin(bsSpot, 78, "SYN-M")},
		held: []protocol.ContainmentBin{{Node: bsHold + "." + bsSpot, BinID: 78, Label: "BIN-78", PayloadCode: "SYN-M", Epoch: 5, HoldAt: &bsHeldAt}},
		door: "/api/containment/unhold", body: map[string]any{"bin_id": 78, "epoch": 5, "hold_at": bsHeldAt},
		core: protocol.AskQualityHold,
		answering: buttonCell{
			offered: "",
			answer:  "200",
			shows:   "-- | offers VERIFY GOOD — RELEASE TO FG",
		},
		silent: buttonCell{
			offered: "",
			answer:  "202 notice: UNHOLD sent, waiting for Core since HH:MM",
			shows:   "-- | offers VERIFY GOOD — RELEASE TO FG | containment page, the held list's BIN-78: UNHOLD sent, waiting for Core since HH:MM",
		},
		restarted: buttonCell{
			offered: "",
			answer:  "202 notice: UNHOLD sent, waiting for Core since HH:MM",
			shows:   "-- | offers VERIFY GOOD — RELEASE TO FG | containment page, the held list's BIN-78: UNHOLD sent, waiting for Core since HH:MM",
		},
		refused: buttonCell{
			offered: "",
			answer:  "400 error: Core's reason",
			shows:   "-- | offers VERIFY GOOD — RELEASE TO FG | containment page, the held list's BIN-78: UNHOLD at HH:MM on bin BIN-78 refused: Core's reason",
		},
		refusedLate: buttonCell{
			offered: "",
			answer:  "202 notice: UNHOLD sent, waiting for Core since HH:MM",
			shows:   "-- | offers VERIFY GOOD — RELEASE TO FG | containment page, the held list's BIN-78: UNHOLD at HH:MM on bin BIN-78 refused: Core's reason",
		},
		changed: buttonCell{
			offered: "",
			answer:  "400 error: the bin changed since you looked",
			shows:   "-- | offers VERIFY GOOD — RELEASE TO FG | containment page, the held list's BIN-78: UNHOLD at HH:MM on bin BIN-78 refused: the bin changed since you looked",
		},
		failed: buttonCell{offered: "", answer: "400 error: Core could not take the hold off. Press again.", shows: "-- | offers VERIFY GOOD — RELEASE TO FG | containment page, the held list's BIN-78: UNHOLD at HH:MM on bin BIN-78: Core could not take the hold off. Press again."},
	}.inEachState(t, together)
}

func TestButtonStates_ChangeoverStart(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "START of a changeover", at: bsMakes,
		bins:   []protocol.NodeBinsRow{bsBin(bsTakes, 75, "SYN-A"), bsBin(bsMakes, 76, "SYN-M"), bsBin(bsOutside, 77, "")},
		counts: map[string]int{bsTakes: 5, bsMakes: 30},
		door:   bsStartDoor, body: bsStart,
		core: protocol.AskChangeoverAct,
		answering: buttonCell{
			offered: "",
			answer:  "200",
			shows:   "30 / 30 · In queue | offers IN QUEUE (grey), SEND TO QUALITY HOLD",
		},
		silent: buttonCell{
			offered: "",
			answer:  "400 notice: cannot start changeover — Core has not answered, nothing was done",
			shows:   "30 / 30 | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
		restarted: buttonCell{
			offered: "",
			answer:  "400 notice: cannot start changeover — Core has not answered, nothing was done",
			shows:   "30 / 30 | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
		refused: buttonCell{
			offered: "",
			answer:  "400 error: cannot start changeover — Core refused it (Core's reason); nothing was changed",
			shows:   "30 / 30 · Changeover not started (amber) · panel: Changeover not started, cannot start changeover — Core refused it (Core's reason); nothing was changed | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
		refusedLate: buttonCell{
			offered: "",
			answer:  "200",
			shows:   "30 / 30 · Changeover not started (amber) · panel: Changeover not started, cannot start changeover — Core refused it (Core's reason); nothing was changed | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
		failed: buttonCell{offered: "", answer: "400 error: cannot start changeover — Core refused it (Core could not act on the process's orders. Press again.); nothing was changed", shows: "30 / 30 · Changeover not started (amber) · panel: Changeover not started, cannot start changeover — Core refused it (Core could not act on the process's orders. Press again.); nothing was changed | offers REQUEST SWAP, SEND TO QUALITY HOLD"},
	}.inEachState(t, together)
}

func TestButtonStates_ChangeoverRelease(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "RELEASE in a changeover", at: bsMakes, panel: "RELEASE: READY",
		bins:   []protocol.NodeBinsRow{bsBin(bsTakes, 75, "SYN-A"), bsBin(bsMakes, 76, "SYN-M"), bsBin(bsOutside, 77, "")},
		counts: map[string]int{bsTakes: 5, bsMakes: 30},
		before: func(r *buttonRig) { r.tapped(bsMakes, bsStartDoor, bsStart, true); r.robotsWait() },
		door:   "/api/processes/{process}/changeover/release?node_id={node}&purpose=ready", body: bsRelease,
		core: protocol.TypeOrderRelease,
		answering: buttonCell{
			offered: "RELEASE: READY",
			answer:  "200",
			shows:   "NO BIN · Robot on its way | offers ROBOT IN TRANSIT (grey), SEND TO QUALITY HOLD",
		},
		silent: buttonCell{
			offered: "RELEASE: READY",
			answer:  "200",
			shows:   "NO BIN · Tap to release (blue) · RELEASE held: waiting for Core | offers RELEASE: READY, SEND TO QUALITY HOLD",
		},
		restarted: buttonCell{
			offered: "RELEASE: READY",
			answer:  "200",
			shows:   "NO BIN · Tap to release (blue) · RELEASE held: waiting for Core | offers RELEASE: READY, SEND TO QUALITY HOLD",
		},
		refused: buttonCell{
			offered: "RELEASE: READY",
			answer:  "200",
			shows:   "NO BIN · Tap to release (blue) · RELEASE refused: Core's reason (amber) | offers RELEASE: READY, SEND TO QUALITY HOLD",
		},
		refusedLate: buttonCell{
			offered: "RELEASE: READY",
			answer:  "200",
			shows:   "NO BIN · Tap to release (blue) · RELEASE refused: Core's reason (amber) | offers RELEASE: READY, SEND TO QUALITY HOLD",
		},
	}.inEachState(t, together)
}

func TestButtonStates_ChangeoverCancel(t *testing.T) {
	t.Parallel()
	buttonRow{
		button: "CANCEL of a changeover", at: bsMakes,
		bins:   []protocol.NodeBinsRow{bsBin(bsTakes, 75, "SYN-A"), bsBin(bsMakes, 76, "SYN-M"), bsBin(bsOutside, 77, "")},
		counts: map[string]int{bsTakes: 5, bsMakes: 30},
		before: func(r *buttonRig) { r.tapped(bsMakes, bsStartDoor, bsStart, true) },
		door:   "/api/processes/{process}/changeover/cancel",
		core:   protocol.AskChangeoverAct,
		does:   (*buttonRig).coreEnds,
		answering: buttonCell{
			offered: "",
			answer:  "200",
			shows:   "30 / 30 | offers REQUEST SWAP, SEND TO QUALITY HOLD",
		},
		silent: buttonCell{
			offered: "",
			answer:  "400 notice: cannot cancel changeover — Core has not answered, nothing was done",
			shows:   "30 / 30 · In queue | offers IN QUEUE (grey), SEND TO QUALITY HOLD",
		},
		restarted: buttonCell{
			offered: "",
			answer:  "400 notice: cannot cancel changeover — Core has not answered, nothing was done",
			shows:   "30 / 30 · In queue | offers IN QUEUE (grey), SEND TO QUALITY HOLD",
		},
		refused: buttonCell{
			offered: "",
			answer:  "400 error: cannot cancel changeover — Core refused it (Core's reason); nothing was changed",
			shows:   "30 / 30 · In queue | offers IN QUEUE (grey), SEND TO QUALITY HOLD",
		},
		refusedLate: buttonCell{
			offered: "",
			answer:  "202 notice: Cancel sent — the changeover is cancelled once its robots in process are clear",
			shows:   "30 / 30 · In queue | offers IN QUEUE (grey), SEND TO QUALITY HOLD",
		},
		failed: buttonCell{offered: "", answer: "400 error: cannot cancel changeover — Core refused it (Core could not act on the process's orders. Press again.); nothing was changed", shows: "30 / 30 · In queue | offers IN QUEUE (grey), SEND TO QUALITY HOLD"},
	}.inEachState(t, together)
}
