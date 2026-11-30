//go:build docker

package dispatch

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// parkFixture wires a dedicated consume loader for PART-X with a pinned home, an
// explicit buffer slot, and an outbound (drain) node, and returns them. Mirrors
// dedicatedLoaderFixture but adds the outbound node the evac drains to.
func parkFixture(t *testing.T, db *store.DB) (home, buffer, outbound *nodes.Node, loaderID int64) {
	t.Helper()
	// testdb.SetupTestData seeds the DEFAULT bin type (needed by makeLoaderBin);
	// dedicatedLoaderFixture creates the PART-X payload + the loader (home + buffer).
	testdb.SetupTestData(t, db)
	home, buffer = dedicatedLoaderFixture(t, db, "consume")
	h, err := db.GetLoaderHomeByPositionNode(home.ID)
	if err != nil || h == nil {
		t.Fatalf("resolve loader home: %v", err)
	}
	loaderID = h.LoaderID
	outbound = &nodes.Node{Name: "LX-OUT", Enabled: true}
	if err := db.CreateNode(outbound); err != nil {
		t.Fatalf("create outbound: %v", err)
	}
	return home, buffer, outbound, loaderID
}

// makeInFlightTo inserts an order on its way to node carrying a bin — a restock
// the park must observe via the Core in-flight authority. The dropoff count reads
// holders, not statuses, so the order holds the carrier it is bringing; the
// carrier stands on a node of its own so it occupies none of the fixture's.
func makeInFlightTo(t *testing.T, db *store.DB, uuid, node string) {
	t.Helper()
	o := &orders.Order{
		EdgeUUID: uuid, StationUID: "test", OrderType: protocol.OrderTypeRetrieveEmpty, Status: "in_transit",
		Quantity: 1, DeliveryNode: node, PayloadCode: "PART-X",
	}
	if err := db.CreateOrder(o); err != nil {
		t.Fatalf("create in-flight order: %v", err)
	}
	src := &nodes.Node{Name: uuid + "-SRC", Enabled: true}
	if err := db.CreateNode(src); err != nil {
		t.Fatalf("create the carrier's source: %v", err)
	}
	carried := createTestBinAtNode(t, db, "PART-X", src.ID, uuid+"-BIN")
	testdb.ClaimBinForTest(t, db, carried.ID, o.ID)
}

// (f) A two-robot swap's supply leg (source is staging, not a loader home; it
// delivers a fresh bin to the home) keeps its home when the home is free: the
// park asks its set-down the one question and finds it clear.
func TestPlaceForDedicatedLoader_SupplyLeg_Untouched(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, _, _, _ := parkFixture(t, db)
	staging := &nodes.Node{Name: "LX-STAGE", Enabled: true}
	if err := db.CreateNode(staging); err != nil {
		t.Fatalf("create staging: %v", err)
	}
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Supply leg: source = staging (not a home), delivery = home.
	supply := &orders.Order{
		EdgeUUID: "supply-1", StationUID: "test", OrderType: protocol.OrderTypeMove, Status: "staged",
		Quantity: 1, SourceNode: staging.Name, DeliveryNode: home.Name, PayloadCode: "PART-X",
	}
	if err := db.CreateOrder(supply); err != nil {
		t.Fatalf("create supply order: %v", err)
	}
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: staging.Name},
		{Action: protocol.ActionDropoff, Node: home.Name},
	}
	d.placeForDedicatedLoader(supply, steps, nil)

	if supply.DeliveryNode != home.Name {
		t.Fatalf("supply leg DeliveryNode = %q, want UNCHANGED %q (park must not touch a supply leg)", supply.DeliveryNode, home.Name)
	}
}

// (g) A two-robot swap supply leg whose source is a dedicated home (picks a
// fresh bin from the home, stages, delivers to the line) is not rerouted: its
// set-downs are at no loader member, so the park's walk never touches them.
// Rerouting it would make the order circular (pickup home, deliver home).
func TestPlaceForDedicatedLoader_SupplyFromHome_Untouched(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, _, outbound, _ := parkFixture(t, db)
	line := &nodes.Node{Name: "ALN-LINE", Enabled: true}
	if err := db.CreateNode(line); err != nil {
		t.Fatalf("create line: %v", err)
	}
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Supply leg: source = home (dedicated home, IS a loader home), delivery = line.
	// Steps mirror the two-robot swap shape: pickup home → stage → wait → pickup → drop line.
	supply := &orders.Order{
		EdgeUUID: "supply-from-home-1", StationUID: "test", OrderType: protocol.OrderTypeComplex, Status: "staged",
		Quantity: 1, SourceNode: home.Name, DeliveryNode: line.Name, PayloadCode: "PART-X",
	}
	if err := db.CreateOrder(supply); err != nil {
		t.Fatalf("create supply order: %v", err)
	}
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: home.Name},
		{Action: protocol.ActionDropoff, Node: outbound.Name},
		{Action: protocol.ActionWait, Node: outbound.Name},
		{Action: protocol.ActionPickup, Node: outbound.Name},
		{Action: protocol.ActionDropoff, Node: line.Name},
	}
	d.placeForDedicatedLoader(supply, steps, nil)

	if supply.DeliveryNode != line.Name {
		t.Fatalf("supply-from-home leg DeliveryNode = %q, want UNCHANGED line %q (the park must not touch a set-down at no loader member)", supply.DeliveryNode, line.Name)
	}
}

// (g') The same guard for a supply leg with no wait: a Sequential A/B line's
// backfill whose inbound source is a dedicated home, pickup home then dropoff
// line (the Edge's BuildSequentialBackfillSteps), made at its removal's
// release, holding the home's full. The park reads no role: the leg's one
// set-down is at its line, no loader member, so the walk never touches it
// (TestScenario_SequentialLine_SwapsThroughItsOwnHome holds it end to end).
func TestPlaceForDedicatedLoader_SequentialBackfillFromHome_Untouched(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, _, _, _ := parkFixture(t, db)
	makeLoaderBin(t, db, "PART-X", home.ID, "home-full", 10, time.Now().UTC())
	line := &nodes.Node{Name: "ALN-SEQ", Enabled: true}
	if err := db.CreateNode(line); err != nil {
		t.Fatalf("create line: %v", err)
	}
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	backfill := &orders.Order{
		EdgeUUID: "seq-backfill-1", StationUID: "test", OrderType: protocol.OrderTypeComplex, Status: "pending",
		Quantity: 1, SourceNode: home.Name, DeliveryNode: line.Name, PayloadCode: "PART-X", ProcessNode: line.Name,
	}
	if err := db.CreateOrder(backfill); err != nil {
		t.Fatalf("create backfill order: %v", err)
	}
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: home.Name},
		{Action: protocol.ActionDropoff, Node: line.Name},
	}
	if wait := d.placeForDedicatedLoader(backfill, steps, nil); wait != "" {
		t.Fatalf("the backfill was told to wait for %s, want it left alone", wait)
	}

	if backfill.DeliveryNode != line.Name || steps[1].Node != line.Name {
		t.Fatalf("sequential backfill DeliveryNode = %q, its drop %q, want both UNCHANGED line %q "+
			"(the park must not touch a set-down at no loader member, waited or not)", backfill.DeliveryNode, steps[1].Node, line.Name)
	}
}

// A supply leg with a staging wait delivering to a home that already holds a
// physical bin routes to the buffer, rather than being delivered to the
// occupied home and faulting on arrival.
func TestPlaceForDedicatedLoader_SupplyWithWait_HomeOccupied_RoutesBuffer(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, outbound, _ := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Physical bin already at the home; no in-flight orders (the case where
	// in-flight-only would falsely clear the home as available).
	makeLoaderBin(t, db, "PART-X", home.ID, "home-occupied", 100, time.Now().UTC())

	staging := &nodes.Node{Name: "LX-STAGE2", Enabled: true}
	if err := db.CreateNode(staging); err != nil {
		t.Fatalf("create staging: %v", err)
	}
	supply := &orders.Order{
		EdgeUUID: "supply-wait-1", StationUID: "test", OrderType: protocol.OrderTypeComplex, Status: "staged",
		Quantity: 1, SourceNode: staging.Name, DeliveryNode: home.Name, PayloadCode: "PART-X",
	}
	if err := db.CreateOrder(supply); err != nil {
		t.Fatalf("create supply order: %v", err)
	}
	steps := []resolvedStep{
		{Action: protocol.ActionWait, Node: staging.Name},
		{Action: protocol.ActionPickup, Node: staging.Name},
		{Action: protocol.ActionDropoff, Node: home.Name},
	}
	d.placeForDedicatedLoader(supply, steps, nil)

	if supply.DeliveryNode != buffer.Name {
		t.Fatalf("DeliveryNode = %q, want BUFFER %q (home physically occupied, supply+wait must not deliver there)",
			supply.DeliveryNode, buffer.Name)
	}
	_ = outbound // fixture requires it; not used by this case
}

// Supply leg with wait step delivering to a free home (no physical bin, no
// in-flight) must still route directly to the home.
func TestPlaceForDedicatedLoader_SupplyWithWait_HomeFree_RoutesHome(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, _, outbound, _ := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	staging := &nodes.Node{Name: "LX-STAGE3", Enabled: true}
	if err := db.CreateNode(staging); err != nil {
		t.Fatalf("create staging: %v", err)
	}
	supply := &orders.Order{
		EdgeUUID: "supply-wait-free-1", StationUID: "test", OrderType: protocol.OrderTypeComplex, Status: "staged",
		Quantity: 1, SourceNode: staging.Name, DeliveryNode: home.Name, PayloadCode: "PART-X",
	}
	if err := db.CreateOrder(supply); err != nil {
		t.Fatalf("create supply order: %v", err)
	}
	steps := []resolvedStep{
		{Action: protocol.ActionWait, Node: staging.Name},
		{Action: protocol.ActionPickup, Node: staging.Name},
		{Action: protocol.ActionDropoff, Node: home.Name},
	}
	d.placeForDedicatedLoader(supply, steps, nil)

	if supply.DeliveryNode != home.Name {
		t.Fatalf("DeliveryNode = %q, want HOME %q (home free, supply+wait should route home)",
			supply.DeliveryNode, home.Name)
	}
	_ = outbound
}

// The release-time link: after placeForDedicatedLoader rewrites DeliveryNode,
// patchRedirectSegments overlays it onto the final dropoff step of a segment
// cut later. The create carries the park too: the park moves the plan the
// pass sends (TestRepoint_APlanningRepointReachesTheCreate).
func TestPlaceForDedicatedLoader_RedirectCarriesParkToFinalDropoff(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, _ := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	line := prNode(t, db, "LX-LINE-REDIR")
	makeLoaderBin(t, db, "PART-X", home.ID, "redir-home-full", 10, time.Now().UTC()) // nobody lifts it: forces buffer
	ret, retSteps := parkSwapPair(t, db, home.Name, line.Name, false)
	d.placeForDedicatedLoader(ret, retSteps, nil)
	if ret.DeliveryNode != buffer.Name {
		t.Fatalf("precondition: DeliveryNode = %q, want buffer %q", ret.DeliveryNode, buffer.Name)
	}

	// Simulate the released final segment (pickup line, dropoff home) and apply
	// the existing redirect overlay.
	segment := []resolvedStep{vsPick(line.Name), vsDrop(home.Name)}
	d.patchRedirectSegments(segment, ret, false)
	if segment[1].Node != buffer.Name {
		t.Fatalf("final dropoff = %q, want buffer %q — patchRedirectSegments must carry the park choice to the fleet", segment[1].Node, buffer.Name)
	}
}

// (d) A restock committed in flight to the home, and N returns placed
// concurrently: none lands on the home. Each takes the buffer or waits; the
// buffer is read now by each, so several may name it, which the claim door
// settles. Run under -race.
func TestPlaceForDedicatedLoader_Race_RestockInFlight_AllYieldBuffer(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, _ := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	line := prNode(t, db, "LX-LINE-RACE")

	makeInFlightTo(t, db, "restock-race", home.Name)

	const n = 8
	rets := make([]*orders.Order, n)
	for i := range rets {
		rets[i] = testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID, o.StationUID, o.OrderType, o.Status = "park-race-"+string(rune('a'+i)), "test", OrderTypeComplex, "staged"
			o.SourceNode, o.DeliveryNode, o.ProcessNode, o.PayloadCode = line.Name, home.Name, line.Name, "PART-X"
		})
	}
	waits := make([]string, n)
	var wg sync.WaitGroup
	for i := range rets {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			waits[i] = d.placeForDedicatedLoader(rets[i],
				[]resolvedStep{vsWait(line.Name), vsPick(line.Name), vsDrop(home.Name)}, nil)
		}(i)
	}
	wg.Wait()

	for i, r := range rets {
		if waits[i] != "" {
			continue
		}
		if r.DeliveryNode != buffer.Name {
			t.Fatalf("order %s DeliveryNode = %q, want the buffer %s or a wait — a restock is in flight to "+
				"the home, so landing there is never-2N violated", r.EdgeUUID, r.DeliveryNode, buffer.Name)
		}
	}
}

// ── a return whose sibling lifts the home's carrier ──────────────────────
//
// parkSwapPair builds a supply leg lifting from the home to the line, and its
// return sibling coming back to the home, both with the line as ProcessNode.
func parkSwapPair(t *testing.T, db *store.DB, home, line string, linkSibling bool) (ret *orders.Order, retSteps []resolvedStep) {
	t.Helper()
	supplySteps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: home},
		{Action: protocol.ActionDropoff, Node: line},
	}
	raw, err := json.Marshal(supplySteps)
	if err != nil {
		t.Fatalf("marshal supply steps: %v", err)
	}
	supply := &orders.Order{
		EdgeUUID: "park-swap-supply", StationUID: "test", OrderType: protocol.OrderTypeComplex, Status: "staged",
		Quantity: 1, SourceNode: home, DeliveryNode: line, ProcessNode: line,
		PayloadCode: "PART-X", StepsJSON: string(raw),
	}
	if err := db.CreateOrder(supply); err != nil {
		t.Fatalf("create supply leg: %v", err)
	}
	retSteps = []resolvedStep{
		{Action: protocol.ActionWait, Node: line},
		{Action: protocol.ActionPickup, Node: line},
		{Action: protocol.ActionDropoff, Node: home},
	}
	ret = &orders.Order{
		EdgeUUID: "park-swap-return", StationUID: "test", OrderType: protocol.OrderTypeComplex, Status: "staged",
		Quantity: 1, SourceNode: line, DeliveryNode: home, ProcessNode: line, PayloadCode: "PART-X",
	}
	if linkSibling {
		ret.SiblingOrderUUID = supply.EdgeUUID
	}
	if err := db.CreateOrder(ret); err != nil {
		t.Fatalf("create return leg: %v", err)
	}
	return ret, retSteps
}

// TestPlaceForDedicatedLoader_ReturnWithWait_SiblingLifting_HoldsHome: the
// carrier on the home is the one the supply sibling lifts, so the return holds
// the home, which makes it in flight to the home and makes the replenishment
// gate yield.
//
// Scar: the return once read the home as occupied by that carrier and yielded
// to a buffer; replenishment filled the free home seconds after the supply
// cleared it, and the returning carrier had nowhere to land and was evicted as
// a ghost at Springfield.
func TestPlaceForDedicatedLoader_ReturnWithWait_SiblingLifting_HoldsHome(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, _ := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	line := &nodes.Node{Name: "LX-LINE", Enabled: true}
	if err := db.CreateNode(line); err != nil {
		t.Fatalf("create line node: %v", err)
	}
	// The carrier the supply sibling is about to lift off the home.
	makeLoaderBin(t, db, "PART-X", home.ID, "sibling-lifts-this", 100, time.Now().UTC())

	ret, retSteps := parkSwapPair(t, db, home.Name, line.Name, true)
	d.placeForDedicatedLoader(ret, retSteps, nil)

	if ret.DeliveryNode != home.Name {
		t.Fatalf("DeliveryNode = %q, want HOME %q — the bin on the home is the one the sibling lifts, "+
			"so the return must hold the home rather than yield it to the replenishment loop (buffer was %q)",
			ret.DeliveryNode, home.Name, buffer.Name)
	}
}

// TestPlaceForDedicatedLoader_ReturnWithWait_ForeignCarrier_RoutesBuffer: a home
// holding a carrier nobody is coming for is occupied, and routing a robot at it
// faults on arrival, so the return goes to the buffer.
func TestPlaceForDedicatedLoader_ReturnWithWait_ForeignCarrier_RoutesBuffer(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, _ := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	line := &nodes.Node{Name: "LX-LINE2", Enabled: true}
	if err := db.CreateNode(line); err != nil {
		t.Fatalf("create line node: %v", err)
	}
	makeLoaderBin(t, db, "PART-X", home.ID, "foreign-carrier", 100, time.Now().UTC())

	// No sibling link: nothing vouches for the carrier standing on the home.
	ret, retSteps := parkSwapPair(t, db, home.Name, line.Name, false)
	d.placeForDedicatedLoader(ret, retSteps, nil)

	if ret.DeliveryNode != buffer.Name {
		t.Fatalf("DeliveryNode = %q, want BUFFER %q — no sibling lifts the carrier on the home, "+
			"so it is a real occupant and the return must not be driven at it",
			ret.DeliveryNode, buffer.Name)
	}
}

// ── the return holds its home, and replenishment yields ─────────────────────
//
// The chain: a swap's supply lifts the carrier off its home; the return is
// placed while that carrier still stands there; if it yields to a buffer the
// unclaimed home is taken by replenishment, and the return later comes home to
// an occupied home and evicts its record. The sequence is staged against a real
// database, since the free-running sim's transit is too short to open the
// window. stageSwapAtHome builds the first link's world: a carrier on the
// home, a supply leg that will lift it, and its return sibling.
func stageSwapAtHome(t *testing.T, db *store.DB, home, line string) (ret *orders.Order, retSteps []resolvedStep) {
	t.Helper()
	supplySteps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: home},
		{Action: protocol.ActionDropoff, Node: line},
	}
	raw, err := json.Marshal(supplySteps)
	if err != nil {
		t.Fatalf("marshal supply steps: %v", err)
	}
	supply := &orders.Order{
		EdgeUUID: "spr-supply", StationUID: "test", OrderType: protocol.OrderTypeComplex, Status: "staged",
		Quantity: 1, SourceNode: home, DeliveryNode: line, ProcessNode: line,
		PayloadCode: "PART-X", StepsJSON: string(raw),
	}
	if err := db.CreateOrder(supply); err != nil {
		t.Fatalf("create supply leg: %v", err)
	}
	retSteps = []resolvedStep{
		{Action: protocol.ActionWait, Node: line},
		{Action: protocol.ActionPickup, Node: line},
		{Action: protocol.ActionDropoff, Node: home},
	}
	ret = &orders.Order{
		EdgeUUID: "spr-return", StationUID: "test", OrderType: protocol.OrderTypeComplex, Status: "staged",
		Quantity: 1, SourceNode: line, DeliveryNode: home, ProcessNode: line,
		PayloadCode: "PART-X", SiblingOrderUUID: supply.EdgeUUID,
	}
	if err := db.CreateOrder(ret); err != nil {
		t.Fatalf("create return leg: %v", err)
	}
	return ret, retSteps
}

// springfieldLoaderFixture builds a produce loader with threshold replenishment
// and a real inbound source, which the shared dedicatedLoaderFixture cannot:
// that combination is what makes ReplenishLoader act at all (it refuses an
// operator-driven loader, and a blank inbound pulls no carriers).
func springfieldLoaderFixture(t *testing.T, db *store.DB) (home, buffer, market *nodes.Node, loaderID int64) {
	t.Helper()
	testdb.SetupTestData(t, db)
	if err := db.CreatePayload(&payloads.Payload{Code: "PART-X", Description: "X", UOPCapacity: 10}); err != nil {
		t.Fatalf("create payload: %v", err)
	}
	for _, n := range []**nodes.Node{&home, &buffer, &market} {
		*n = &nodes.Node{Enabled: true}
	}
	home.Name, buffer.Name, market.Name = "SPR-HOME", "SPR-BUF", "SPR-MARKET"
	for _, n := range []*nodes.Node{home, buffer, market} {
		if err := db.CreateNode(n); err != nil {
			t.Fatalf("create node %s: %v", n.Name, err)
		}
	}
	var err error
	loaderID, err = db.CreateLoader(store.Loader{
		Name: "SPR-LOADER", Role: "produce", Layout: "dedicated_positions",
		Replenishment: "threshold", InboundSource: market.Name,
	})
	if err != nil {
		t.Fatalf("create loader: %v", err)
	}
	if err := db.UpsertLoaderHome(store.LoaderHome{
		LoaderID: loaderID, PositionNodeID: home.ID, PayloadCode: "PART-X", Kind: loaders.HomeKindHome,
	}); err != nil {
		t.Fatalf("upsert home: %v", err)
	}
	if err := db.UpsertLoaderHome(store.LoaderHome{
		LoaderID: loaderID, PositionNodeID: buffer.ID, Kind: loaders.HomeKindBuffer,
	}); err != nil {
		t.Fatalf("upsert buffer: %v", err)
	}
	return home, buffer, market, loaderID
}

// TestSpringfieldIncident_ReturnHoldsHome_ReplenishYields: the return holds its
// home, and because it holds it the replenishment loop yields instead of taking
// the position: holding the home makes the return in flight to it
// (orders.InFlightForDropoffSQL), which the replenishment gate reads.
//
// Scar: two carriers ended a Springfield shift stranded at _TRANSIT with their
// records evicted, replenishment having taken a home 3.8 seconds after a
// supply lifted from it.
func TestSpringfieldIncident_ReturnHoldsHome_ReplenishYields(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, loaderID := springfieldLoaderFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	line := &nodes.Node{Name: "SPR-LINE", Enabled: true}
	if err := db.CreateNode(line); err != nil {
		t.Fatalf("create line node: %v", err)
	}
	// Link 1: the carrier the supply leg is about to lift, still on its home.
	makeLoaderBin(t, db, "PART-X", home.ID, "spr-on-home", 100, time.Now().UTC())

	ret, retSteps := stageSwapAtHome(t, db, home.Name, line.Name)
	d.placeForDedicatedLoader(ret, retSteps, nil)

	// Link 2, corrected: the occupant is this swap's own, so the home is held.
	if ret.DeliveryNode != home.Name {
		t.Fatalf("return DeliveryNode = %q, want HOME %q — yielding here is the defect: it leaves the "+
			"home claimed by nobody for the replenishment loop to take (buffer was %q)",
			ret.DeliveryNode, home.Name, buffer.Name)
	}

	// Link 3: the replenishment loop runs against that same home. Holding the
	// home made the return in flight to it, the only thing that makes this gate
	// yield (orders.InFlightForDropoffSQL).
	cfg, ok, err := d.LoadReplenishConfig(loaderID)
	if err != nil || !ok {
		t.Fatalf("load replenish config for loader %d: ok=%v err=%v", loaderID, ok, err)
	}
	// A real shortfall, so the loop sizes a carrier and asks the capacity gate
	// about the home; without it, it skips at BinsToReachThreshold.
	res, err := d.ReplenishLoader(ReplenishRequest{
		Origin: ReplenishByThreshold, OrderType: OrderTypeRetrieveEmpty,
		StationID: "test", LoaderID: loaderID, PayloadCode: "PART-X", MemberNode: home.Name,
		Threshold: 100, CurrentUOP: 0, PerBinCapacity: 10,
	}, cfg)
	if err != nil {
		t.Fatalf("replenish: %v", err)
	}
	for _, o := range res.Created {
		if o != nil && o.DeliveryNode == home.Name {
			t.Fatalf("replenish created order %d into %s while the return leg is inbound to it — "+
				"this is the extra carrier that turns a two-carrier cycle into three, and every one "+
				"of them permanently consumes a pool slot", o.ID, home.Name)
		}
	}
	if cause, held := res.HeldBy[home.Name]; !held {
		t.Fatalf("replenish did not yield %s (held=%v) — the in-flight arm did not see the return leg",
			home.Name, res.HeldBy)
	} else {
		t.Logf("replenish correctly yielded %s: %s", home.Name, cause)
	}
}

// mismatchFixture adds a second pinned home (PART-Y) to the park fixture's
// loader and a line node, so a return can carry a carrier that belongs
// somewhere other than where it was pointed.
func mismatchFixture(t *testing.T, db *store.DB, loaderID int64, lineName string) (ownHome, line *nodes.Node) {
	t.Helper()
	if err := db.CreatePayload(&payloads.Payload{Code: "PART-Y", Description: "Y", UOPCapacity: 10}); err != nil {
		t.Fatalf("create payload PART-Y: %v", err)
	}
	ownHome = &nodes.Node{Name: "LX-P2", Enabled: true}
	if err := db.CreateNode(ownHome); err != nil {
		t.Fatalf("create PART-Y home: %v", err)
	}
	if err := db.UpsertLoaderHome(store.LoaderHome{
		LoaderID: loaderID, PositionNodeID: ownHome.ID, PayloadCode: "PART-Y", Kind: loaders.HomeKindHome,
	}); err != nil {
		t.Fatalf("upsert PART-Y home: %v", err)
	}
	line = &nodes.Node{Name: lineName, Enabled: true}
	if err := db.CreateNode(line); err != nil {
		t.Fatalf("create line node: %v", err)
	}
	return ownHome, line
}

// TestPlaceForDedicatedLoader_WrongPayloadCarrier_RoutesToOwnHome: a return
// carrying a carrier of another part is routed to its own part's home, though
// the home it was pointed at reads clear (its own carrier being lifted by the
// sibling): a home empty is not empty for this bin. The destination comes from
// the claim for the style being requested, so after a changeover the outgoing
// style's carrier can be pointed at the incoming style's home.
//
// Scar: at Springfield a carrier of the outgoing style parked on the incoming
// style's home for over eleven hours.
func TestPlaceForDedicatedLoader_WrongPayloadCarrier_RoutesToOwnHome(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, loaderID := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	ownHome, line := mismatchFixture(t, db, loaderID, "LX-LINE-MM")

	// The carrier standing on the line is the OUTGOING style's.
	makeLoaderBin(t, db, "PART-Y", line.ID, "outgoing-style-carrier", 72, time.Now().UTC())
	// And the home holds its own carrier, which the sibling is about to lift:
	// the condition that makes the home read clear.
	makeLoaderBin(t, db, "PART-X", home.ID, "sibling-lifts-this", 100, time.Now().UTC())

	ret, retSteps := parkSwapPair(t, db, home.Name, line.Name, true)
	d.placeForDedicatedLoader(ret, retSteps, nil)

	if ret.DeliveryNode == home.Name {
		t.Fatalf("DeliveryNode = %q — a PART-Y carrier parked on PART-X's pinned home. The home read "+
			"CLEAR because its own bin was being lifted by the sibling, and nothing asked whether the "+
			"ARRIVING carrier belonged there. This is SPR 2026-09-03 exactly.", ret.DeliveryNode)
	}
	if ret.DeliveryNode != ownHome.Name {
		t.Fatalf("DeliveryNode = %q, want PART-Y's OWN home %q — buffer (%q) is the fallback for when "+
			"the carrier's home is unavailable, not the answer when it is free",
			ret.DeliveryNode, ownHome.Name, buffer.Name)
	}
}

// TestPlaceForDedicatedLoader_WrongPayloadCarrier_OwnHomeOccupied_RoutesBuffer:
// the carrier does not belong on the home it was pointed at and its own home is
// occupied, so a buffer is the answer.
func TestPlaceForDedicatedLoader_WrongPayloadCarrier_OwnHomeOccupied_RoutesBuffer(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, loaderID := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	ownHome, line := mismatchFixture(t, db, loaderID, "LX-LINE-MM2")

	makeLoaderBin(t, db, "PART-Y", line.ID, "outgoing-style-carrier", 72, time.Now().UTC())
	makeLoaderBin(t, db, "PART-X", home.ID, "sibling-lifts-this", 100, time.Now().UTC())
	// PART-Y's own home is already taken.
	makeLoaderBin(t, db, "PART-Y", ownHome.ID, "own-home-occupied", 500, time.Now().UTC())

	ret, retSteps := parkSwapPair(t, db, home.Name, line.Name, true)
	d.placeForDedicatedLoader(ret, retSteps, nil)

	if ret.DeliveryNode != buffer.Name {
		t.Fatalf("DeliveryNode = %q, want BUFFER %q — the carrier does not belong on %q and its own "+
			"home %q is occupied, so a buffer is the only correct landing",
			ret.DeliveryNode, buffer.Name, home.Name, ownHome.Name)
	}
}

// TestPlaceForDedicatedLoader_SpentCarrier_BlankPayload_HoldsHome: a spent
// carrier's payload is cleared on release, so the normal return carries
// payload "". Diverting those would send every swap return to buffer and
// exhaust the pool; a blank carrier still holds its home.
func TestPlaceForDedicatedLoader_SpentCarrier_BlankPayload_HoldsHome(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, loaderID := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, line := mismatchFixture(t, db, loaderID, "LX-LINE-SPENT")

	// A carrier with no manifest at all: what a released, spent bin looks like.
	bt, err := db.GetBinTypeByCode("DEFAULT")
	if err != nil {
		t.Fatalf("get DEFAULT bin type: %v", err)
	}
	spent := &bins.Bin{BinTypeID: bt.ID, Label: "spent-carrier", NodeID: &line.ID, Status: "available"}
	if err := db.CreateBin(spent); err != nil {
		t.Fatalf("create spent carrier: %v", err)
	}
	makeLoaderBin(t, db, "PART-X", home.ID, "sibling-lifts-this", 100, time.Now().UTC())

	ret, retSteps := parkSwapPair(t, db, home.Name, line.Name, true)
	d.placeForDedicatedLoader(ret, retSteps, nil)

	if ret.DeliveryNode != home.Name {
		t.Fatalf("DeliveryNode = %q, want HOME %q — a spent carrier has a cleared payload and belongs "+
			"on its home. Treating blank as a mismatch diverts every ordinary return to buffer (%q).",
			ret.DeliveryNode, home.Name, buffer.Name)
	}
}

// TestPlaceForDedicatedLoader_ForeignCarrier_BufferFull_Waits: with no safe
// destination (the home holds a carrier nobody is coming for, every buffer slot
// taken) the leg waits for a home or a buffer, and the next pass takes the
// buffer once it frees.
//
// Scar: at Springfield such an evac was dispatched onto the occupied home and
// the robot faulted there, while a buffer slot freed minutes before it arrived.
func TestPlaceForDedicatedLoader_ForeignCarrier_BufferFull_Waits(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, _ := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	line := &nodes.Node{Name: "LX-LINE-WAIT", Enabled: true}
	if err := db.CreateNode(line); err != nil {
		t.Fatalf("create line node: %v", err)
	}
	makeLoaderBin(t, db, "PART-X", home.ID, "wait-foreign-full", 100, time.Now().UTC())
	parked := makeLoaderBin(t, db, "PART-X", buffer.ID, "wait-buffer-partial", 40, time.Now().UTC())

	// No sibling link: nothing in this swap lifts the carrier on the home.
	ret, retSteps := parkSwapPair(t, db, home.Name, line.Name, false)
	if got := d.placeForDedicatedLoader(ret, retSteps, nil); got != home.Name {
		t.Fatalf("waitHome = %q, want %q — the home holds a carrier nobody is lifting and the only "+
			"buffer is full, so the leg must wait rather than be dispatched onto the home", got, home.Name)
	}

	// The buffer frees; the next scanner pass must take it.
	if err := db.DeleteBin(parked.ID); err != nil {
		t.Fatalf("free the buffer: %v", err)
	}
	if got := d.placeForDedicatedLoader(ret, retSteps, nil); got != "" {
		t.Fatalf("waitHome = %q after the buffer freed, want \"\" (placed)", got)
	}
	if ret.DeliveryNode != buffer.Name {
		t.Fatalf("DeliveryNode = %q, want BUFFER %q once it frees", ret.DeliveryNode, buffer.Name)
	}
}

// The plain swap at a dedicated home with no free buffer must NOT wait: the full
// on the home is the one this swap's own supply leg lifts, so the home is the
// return's destination and nothing needs a buffer.
func TestPlaceForDedicatedLoader_SiblingLifting_BufferFull_HoldsHomeWithoutWaiting(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, _ := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	line := &nodes.Node{Name: "LX-LINE-SWAP", Enabled: true}
	if err := db.CreateNode(line); err != nil {
		t.Fatalf("create line node: %v", err)
	}
	makeLoaderBin(t, db, "PART-X", home.ID, "swap-sibling-lifts", 100, time.Now().UTC())
	makeLoaderBin(t, db, "PART-X", buffer.ID, "swap-buffer-full", 40, time.Now().UTC())

	ret, retSteps := parkSwapPair(t, db, home.Name, line.Name, true)
	if got := d.placeForDedicatedLoader(ret, retSteps, nil); got != "" {
		t.Fatalf("waitHome = %q, want \"\" — the sibling lifts the carrier on the home, so a full "+
			"buffer is irrelevant and a plain swap must never queue", got)
	}
	if ret.DeliveryNode != home.Name {
		t.Fatalf("DeliveryNode = %q, want HOME %q", ret.DeliveryNode, home.Name)
	}
}

// TestSpotClearAt_PassContextDecidesAsTheReads: the park's spot question
// (placeSetDown's clearAtStep) takes the sibling whose lift it credits from the
// pair pass when the pass holds it, with the pickups it claimed there, instead
// of reading the sibling's uuid and row (siblingLeg). Each shape is asked both
// ways and answers alike, as the shape says; a context holding another leg
// falls back to the reads.
func TestSpotClearAt_PassContextDecidesAsTheReads(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name          string
		occupied      bool
		supplyLifts   string // "" = the home
		foreignInPass bool
		want          bool
	}{
		{name: "occupied, the sibling lifts the home", occupied: true, want: true},
		{name: "occupied, the sibling lifts elsewhere", occupied: true, supplyLifts: "LX-ELSEWHERE", want: false},
		{name: "empty home", want: true},
		{name: "the pass holds a leg that is not the sibling", occupied: true, foreignInPass: true, want: true},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			home, _, _, _ := parkFixture(t, db)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
			line := &nodes.Node{Name: "LX-HC-LINE", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(line), "create line node")
			var onHome *bins.Bin
			if c.occupied {
				onHome = makeLoaderBin(t, db, "PART-X", home.ID, "on-the-home", 100, time.Now().UTC())
			}
			ret, retSteps := parkSwapPair(t, db, home.Name, line.Name, true)
			supply, err := db.GetOrderByUUID("park-swap-supply")
			testutil.MustNoErr(t, err, "load supply")
			if c.supplyLifts != "" {
				steps := []resolvedStep{vsPick(c.supplyLifts), vsDrop(line.Name)}
				testutil.MustNoErr(t, db.UpdateOrderStepsJSON(supply.ID, string(mustJSON(t, steps))), "re-plan supply")
				supply, err = db.GetOrderByUUID("park-swap-supply")
				testutil.MustNoErr(t, err, "reload supply")
			}
			partner := supply
			if c.foreignInPass {
				partner = &orders.Order{ID: supply.ID + 1000, EdgeUUID: "someone-else", StepsJSON: "[]"}
			}
			steps, ok := decodeSteps(partner.StepsJSON)
			if !ok {
				steps = nil
			}
			pc := &pairPass{partner: partner, steps: steps}
			for k, s := range steps {
				if onHome != nil && s.Action == protocol.ActionPickup && s.Node == home.Name {
					pc.claimed = append(pc.claimed, reservedPickup{stepIndex: k, nodeName: home.Name, binID: onHome.ID})
				}
			}

			last := lastDropIndex(retSteps)
			read := d.clearAtStep(ret, retSteps, last, home.Name, nil).Clear
			fromPass := d.clearAtStep(ret, retSteps, last, home.Name, pc).Clear
			if read != c.want || fromPass != c.want {
				t.Fatalf("reads %v, pass context %v, want %v for both", read, fromPass, c.want)
			}
		})
	}
}
