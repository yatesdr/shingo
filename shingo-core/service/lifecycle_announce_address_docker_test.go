//go:build docker

package service

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/plantclaims"
)

// A lifecycle announcement (bumpEpoch's, announceCount's) is addressed by the
// landing's rule for a placement with no order: not a seat, not sent; one
// claiming station, to it; several, to each; none, the last arm (every
// registered Edge).

// adjustmentDsts returns the destination station of every UOPAdjustment row
// in the outbox for binID ("" is the broadcast address).
func adjustmentDsts(t *testing.T, db *store.DB, binID int64) []string {
	t.Helper()
	rows, err := db.Query(`SELECT payload FROM outbox WHERE msg_type=$1 ORDER BY id`,
		"data."+protocol.SubjectUOPAdjustment)
	testutil.MustNoErr(t, err, "read outbox")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var raw []byte
		testutil.MustNoErr(t, rows.Scan(&raw), "scan")
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(raw, &env), "decode envelope")
		var data protocol.Data
		testutil.MustNoErr(t, env.DecodePayload(&data), "decode data")
		var adj protocol.UOPAdjustment
		testutil.MustNoErr(t, json.Unmarshal(data.Body, &adj), "decode adjustment")
		if adj.BinID == binID {
			out = append(out, env.Dst.Station)
		}
	}
	testutil.MustNoErr(t, rows.Err(), "rows")
	return out
}

// claimSeat records station as claiming node in the claims mirror, as its
// plant.claims report would.
func claimSeat(t *testing.T, db *store.DB, process, station, node string) {
	t.Helper()
	_, err := db.ReplacePlantClaimsFromStation(process, station,
		[]plantclaims.StyleRow{{ProcessID: process, StyleID: process + "-RUN", IsActive: true}},
		[]plantclaims.ClaimRow{{ProcessID: process, StyleID: process + "-RUN", CoreNodeName: node,
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSequential, PayloadCode: "PART-A", UOPCapacity: 100}}, nil, 0)
	testutil.MustNoErr(t, err, "mirror: "+station+" claims "+node)
}

// claimSeatBeforeOneStation is claimSeat for a second station at a node one
// other station claims, mirrored as Core mirrored it before one node, one
// station: the double claim a plant upgraded with one carries, which Core
// keeps (testdb.MirrorBeforeOneStation).
func claimSeatBeforeOneStation(t *testing.T, db *store.DB, process, station, node string) {
	t.Helper()
	holders, err := db.StationsClaimingNode(node)
	testutil.MustNoErr(t, err, "who claims "+node)
	if len(holders) != 1 {
		t.Fatalf("setup: %s is claimed by %v, want one station before the second", node, holders)
	}
	testdb.MirrorBeforeOneStation(t, db, holders[0], func() { claimSeat(t, db, process, station, node) })
}

// ownedSeat creates a seat node that station claims: where a lifecycle
// announcement for a bin at it goes to that station alone.
func ownedSeat(t *testing.T, db *store.DB, name, station string) *nodes.Node {
	t.Helper()
	n := unclaimedSeat(t, db, name)
	claimSeat(t, db, "PROC-"+name, station, n.Name)
	return n
}

func twoEdges(t *testing.T, db *store.DB, a, b string) {
	t.Helper()
	registerEdgeSchema(t, db, a, edgeSchema)
	registerEdgeSchema(t, db, b, edgeSchema)
}

// TestLifecycleAnnounce_ALoadAtAnOwnedSeatGoesToItsStationOnly: a load at a
// seat station A claims, on a plant with A and B: one row, to A.
func TestLifecycleAnnounce_ALoadAtAnOwnedSeatGoesToItsStationOnly(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	svc := announcingService(db)
	const a, b = "edge-la-a.line", "edge-la-b.line"
	twoEdges(t, db, a, b)
	seat := unclaimedSeat(t, db, "PLK-LA-W1")
	claimSeat(t, db, "LOADER-LA", a, seat.Name)

	bin := createTestBin(t, db, seat.ID, "BIN-LA-LOAD", "", 0)
	_, err := svc.SetForProduction(bin.ID, `{"items":[{"catid":"PART-A","qty":40}]}`, "PART-A", 40, protocol.DeclaredByPerson)
	testutil.MustNoErr(t, err, "the load")

	if got := adjustmentDsts(t, db, bin.ID); !slices.Equal(got, []string{a}) {
		t.Fatalf("load announcement rows addressed to %q, want exactly one, to %q (none to %q)", got, a, b)
	}
}

// TestLifecycleAnnounce_AClearAtAnOwnedSeatGoesToItsStationOnly: the clear's
// bump, the same rule.
func TestLifecycleAnnounce_AClearAtAnOwnedSeatGoesToItsStationOnly(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	svc := announcingService(db)
	const a, b = "edge-lc-a.line", "edge-lc-b.line"
	twoEdges(t, db, a, b)
	seat := unclaimedSeat(t, db, "FGN-LC-01")
	claimSeat(t, db, "DRAIN-LC", a, seat.Name)

	bin := createTestBin(t, db, seat.ID, "BIN-LC-CLEAR", "PART-A", 30)
	_, err := svc.ClearForReuse(bin.ID, nil, protocol.DeclaredByPerson)
	testutil.MustNoErr(t, err, "the clear")

	if got := adjustmentDsts(t, db, bin.ID); !slices.Equal(got, []string{a}) {
		t.Fatalf("clear announcement rows addressed to %q, want exactly one, to %q", got, a)
	}
}

// TestLifecycleAnnounce_ABumpAtStorageSendsNothing: a storage node is not a
// seat; no Edge models it.
func TestLifecycleAnnounce_ABumpAtStorageSendsNothing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := announcingService(db)
	twoEdges(t, db, "edge-ls-a.line", "edge-ls-b.line")

	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-LS-CLEAR", "PART-A", 30)
	_, err := svc.ClearForReuse(bin.ID, nil, protocol.DeclaredByLifecycle)
	testutil.MustNoErr(t, err, "the clear")

	if got := adjustmentDsts(t, db, bin.ID); len(got) != 0 {
		t.Fatalf("a bump at storage enqueued %d announcement row(s) (to %q), want none", len(got), got)
	}
}

// TestLifecycleAnnounce_ACountAtAnOwnedSeatGoesToItsStation: announceCount,
// the same rule.
func TestLifecycleAnnounce_ACountAtAnOwnedSeatGoesToItsStation(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	binSvc := NewBinService(db, announcingService(db))
	const a, b = "edge-lk-a.line", "edge-lk-b.line"
	twoEdges(t, db, a, b)
	seat := unclaimedSeat(t, db, "ALN-LK-01")
	claimSeat(t, db, "WELD-LK", a, seat.Name)

	bin := createTestBin(t, db, seat.ID, "BIN-LK-COUNT", "PART-A", 30)
	fresh, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	_, err = binSvc.RecordCount(fresh, 25, "operator-under-test")
	testutil.MustNoErr(t, err, "the count")

	if got := adjustmentDsts(t, db, bin.ID); !slices.Equal(got, []string{a}) {
		t.Fatalf("count announcement rows addressed to %q, want exactly one, to %q", got, a)
	}
}

// TestLifecycleAnnounce_AnUnclaimedSeatTakesTheLastArm: no station claims the
// seat and there is no order: every registered Edge, each addressed.
func TestLifecycleAnnounce_AnUnclaimedSeatTakesTheLastArm(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	svc := announcingService(db)
	const a, b = "edge-lu-a.line", "edge-lu-b.line"
	twoEdges(t, db, a, b)
	seat := unclaimedSeat(t, db, "PLK-LU-W1")

	bin := createTestBin(t, db, seat.ID, "BIN-LU-LOAD", "", 0)
	_, err := svc.SetForProduction(bin.ID, `{"items":[{"catid":"PART-A","qty":40}]}`, "PART-A", 40, protocol.DeclaredByPerson)
	testutil.MustNoErr(t, err, "the load")

	got := adjustmentDsts(t, db, bin.ID)
	slices.Sort(got)
	if !slices.Equal(got, []string{a, b}) {
		t.Fatalf("load at an unclaimed seat addressed to %q, want one row to each of %q and %q", got, a, b)
	}
}

// TestLifecycleAnnounce_ASeatTwoStationsClaimGoesToBoth: several claiming: a
// correction goes to each.
func TestLifecycleAnnounce_ASeatTwoStationsClaimGoesToBoth(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	svc := announcingService(db)
	const a, b = "edge-l2-a.line", "edge-l2-b.line"
	twoEdges(t, db, a, b)
	seat := unclaimedSeat(t, db, "ALN-L2-01")
	claimSeat(t, db, "WELD-L2A", a, seat.Name)
	claimSeatBeforeOneStation(t, db, "WELD-L2B", b, seat.Name)

	bin := createTestBin(t, db, seat.ID, "BIN-L2-CLEAR", "PART-A", 30)
	_, err := svc.ClearForReuse(bin.ID, nil, protocol.DeclaredByLifecycle)
	testutil.MustNoErr(t, err, "the clear")

	got := adjustmentDsts(t, db, bin.ID)
	slices.Sort(got)
	if !slices.Equal(got, []string{a, b}) {
		t.Fatalf("a seat two stations claim got announcement rows to %q, want one to each of %q and %q", got, a, b)
	}
}

// TestLifecycleAnnounce_ALoadAtAPublishedLoaderWindowGoesToItsStation: the
// loader window no claim names, published as a position: the load's
// announcement goes to the publishing station alone, not the last arm.
func TestLifecycleAnnounce_ALoadAtAPublishedLoaderWindowGoesToItsStation(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	svc := announcingService(db)
	const a, b = "edge-lp-a.line", "edge-lp-b.line"
	twoEdges(t, db, a, b)
	seat := unclaimedSeat(t, db, "PLK-LP-W1")
	_, err := db.ReplacePlantClaimsFromStation("LOADER-LP", a,
		[]plantclaims.StyleRow{{ProcessID: "LOADER-LP", StyleID: "LOADER-LP-RUN", IsActive: true}},
		nil, []string{seat.Name}, 0)
	testutil.MustNoErr(t, err, "mirror: station a publishes the loader window as a position")

	bin := createTestBin(t, db, seat.ID, "BIN-LP-LOAD", "", 0)
	_, err = svc.SetForProduction(bin.ID, `{"items":[{"catid":"PART-A","qty":40}]}`, "PART-A", 40, protocol.DeclaredByPerson)
	testutil.MustNoErr(t, err, "the load")

	if got := adjustmentDsts(t, db, bin.ID); !slices.Equal(got, []string{a}) {
		t.Fatalf("load at a published loader window addressed to %q, want exactly one, to %q", got, a)
	}
}

// TestLifecycleAnnounce_ACountInAGroupGoesToTheStationPublishingTheChild: a
// person's count on a bin at a group's child a station publishes is announced
// to that station alone (bins.LifecycleAddressSQL reads the landing's
// not-a-seat judgement); at the child nobody claims it is told to nobody, not
// the last arm (the storage-slot guard). Budgets, exact: 15 statements at the
// published child (the count's 8, its audit_log row, the stations its count
// anchors at locked first (audit.LockAnchorsTx, two), the count it declares in
// bin_declarations, its seat's count correction as of before any row of the
// station's log, which has sent no page (its state read and its write, two),
// and the outbox row), 11 at the other (one to lock no station).
func TestLifecycleAnnounce_ACountInAGroupGoesToTheStationPublishingTheChild(t *testing.T) {
	t.Parallel()
	g := newGroupSeats(t, "syn-seat-count")
	svc := NewBinService(g.cdb, announcingService(g.cdb))
	for _, c := range []groupChild{
		{name: "published child", node: g.published, seat: true, budget: 15},
		{name: "child nobody claims", node: g.unclaimed, seat: false, budget: 11},
	} {
		bin := createTestBin(t, g.db, c.node.ID, c.node.Name+"-BIN", "PART-A", 60)
		b, err := g.db.GetBin(bin.ID)
		testutil.MustNoErr(t, err, c.name+": read the bin")
		g.counter.Reset()
		_, err = svc.RecordCount(b, 55, "operator")
		testutil.MustNoErr(t, err, c.name+": the count")
		cost, why := g.counter.Count(), testutil.StatementBreakdown(g.counter.Statements())
		got := adjustmentDsts(t, g.db, bin.ID)
		if c.seat && !slices.Equal(got, []string{g.a}) {
			t.Errorf("%s %s: the count announced to %q, want exactly one row, to the publishing station %q", c.name, c.node.Name, got, g.a)
		}
		if !c.seat && len(got) != 0 {
			t.Errorf("%s %s: the count announced to %q, want nobody (storage, not the last arm)", c.name, c.node.Name, got)
		}
		if cost != c.budget {
			t.Errorf("%s %s: the count cost %d statements, want exactly %d\n%s", c.name, c.node.Name, cost, c.budget, why)
		}
	}
}

// twoClaimSeat is a seat two stations claim with a bin on it that only a has
// counted: a's cursor in the generation is net -6 at seq 2, and b has none.
func twoClaimSeat(t *testing.T, label, a, b string) (*BinService, int64, int64) {
	t.Helper()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	twoEdges(t, db, a, b)
	seat := unclaimedSeat(t, db, "SEAT-"+label)
	claimSeat(t, db, "PROC-A-"+label, a, seat.Name)
	claimSeatBeforeOneStation(t, db, "PROC-B-"+label, b, seat.Name)
	bin := createTestBin(t, db, seat.ID, label, "PART-A", 100)
	epoch := binEpoch(t, db, bin.ID)
	cursorAt(t, db, a, bin.ID, epoch, 2, new(int64(-6)))
	return NewBinService(db, manifest), bin.ID, epoch
}

// TestLifecycleAnnounce_EveryCorrectionAtATwoClaimSeat: the other two
// corrections of TestLifecycleAnnounce_ASeatTwoStationsClaimGoesToBoth's
// rule, at a seat two stations claim: a person's count and a person's reset.
// Each goes to both as Core's own, so it binds neither, and each copy is
// fenced at its own station's stream.
func TestLifecycleAnnounce_EveryCorrectionAtATwoClaimSeat(t *testing.T) {
	t.Parallel()
	const a, b = "edge-tc-a.line", "edge-tc-b.line"
	wantBoth := func(t *testing.T, what string, db *store.DB, binID int64, count int, epoch, aNet, aSeq int64) map[string]protocol.UOPAdjustment {
		t.Helper()
		got := fencedTo(t, db, binID)
		if len(got) != 2 {
			t.Fatalf("%s at a seat two stations claim went to %d stations (%+v), want both", what, len(got), got)
		}
		for st, fence := range map[string][2]int64{a: {aNet, aSeq}, b: {0, 0}} {
			adj := got[st]
			if adj.Actor != protocol.ActorCoreLifecycle || adj.NewRemaining != count || adj.Epoch != epoch {
				t.Errorf("%s to %s says %d at epoch %d by %q, want %d at %d by %q (a person would bind the empty seat)",
					what, st, adj.NewRemaining, adj.Epoch, adj.Actor, count, epoch, protocol.ActorCoreLifecycle)
			}
			assertFence(t, what, st, adj, fence[0], fence[1])
		}
		return got
	}

	t.Run("a person's count", func(t *testing.T) {
		t.Parallel()
		svc, binID, epoch := twoClaimSeat(t, "BIN-TC-COUNT", a, b)
		fresh, err := svc.db.GetBin(binID)
		testutil.MustNoErr(t, err, "read bin")
		_, err = svc.RecordCount(fresh, 50, "operator-under-test")
		testutil.MustNoErr(t, err, "RecordCount")
		wantBoth(t, "the count", svc.db, binID, 50, epoch, -6, 2)
	})

	t.Run("a person's reset", func(t *testing.T) {
		t.Parallel()
		svc, binID, epoch := twoClaimSeat(t, "BIN-TC-RESET", a, b)
		_, err := svc.manifest.ClearForReuse(binID, nil, protocol.DeclaredByPerson)
		testutil.MustNoErr(t, err, "the reset")
		for st, adj := range wantBoth(t, "the reset", svc.db, binID, 0, epoch+1, 0, 0) {
			if !adj.PayloadKnown {
				t.Errorf("the reset to %s names no part: a person's reset says what the carrier holds", st)
			}
		}
	})
}

// TestLandingStations_SeveralClaimants: the landing's rule where several
// stations claim the node. A landing binds, so it needs one addressee: the
// order's station when it is one of them, else nobody, though corrections go
// to every claimant.
func TestLandingStations_SeveralClaimants(t *testing.T) {
	t.Parallel()
	a, b := plantclaims.AddressedStation{StationID: "a"}, plantclaims.AddressedStation{StationID: "b"}
	both := []plantclaims.AddressedStation{a, b}
	for _, tc := range []struct {
		name  string
		order plantclaims.AddressedStation
		want  []plantclaims.AddressedStation
	}{
		{name: "no order"},
		{name: "an order of one of them", order: b, want: []plantclaims.AddressedStation{b}},
		{name: "an order of a third", order: plantclaims.AddressedStation{StationID: "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := landingStations(plantclaims.LandingAddress{Claiming: both, Order: tc.order}); !slices.Equal(got, tc.want) {
				t.Errorf("landing at a seat two claim goes to %v, want %v", got, tc.want)
			}
		})
	}
}

// TestClaimingStations_AStaleStationsClaimsCount: the claimants are read from
// the mirror with no look at the registry's status, so a station that stopped
// heartbeating still claims what it last reported. It stays one of two
// claimants, and it alone takes what lands at a seat only it claims.
func TestClaimingStations_AStaleStationsClaimsCount(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	const old, live = "edge-st-old.line", "edge-st-live.line"
	twoEdges(t, db, old, live)
	shared, alone := unclaimedSeat(t, db, "ALN-ST-01"), unclaimedSeat(t, db, "ALN-ST-02")
	claimSeat(t, db, "WELD-ST-OLD-1", old, shared.Name)
	claimSeat(t, db, "WELD-ST-OLD-2", old, alone.Name)
	claimSeatBeforeOneStation(t, db, "WELD-ST-LIVE", live, shared.Name)
	_, err := db.Exec(`UPDATE edge_registry SET status = 'stale' WHERE station_uid = $1`, old)
	testutil.MustNoErr(t, err, "the old station goes stale")

	for node, want := range map[string][]string{shared.Name: {live, old}, alone.Name: {old}} {
		got, err := db.StationsClaimingNode(node)
		testutil.MustNoErr(t, err, "claimants of "+node)
		if !slices.Equal(got, want) {
			t.Errorf("claimants of %s = %q, want %q: a stale station's claims count", node, got, want)
		}
	}
	bin := createTestBin(t, db, alone.ID, "BIN-ST-CLEAR", "PART-A", 30)
	_, err = announcingService(db).ClearForReuse(bin.ID, nil, protocol.DeclaredByLifecycle)
	testutil.MustNoErr(t, err, "the clear")
	if got := adjustmentDsts(t, db, bin.ID); !slices.Equal(got, []string{old}) {
		t.Errorf("a clear at the stale station's seat went to %q, want it alone (%q)", got, old)
	}
}

// TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow: every door
// that announces a count it made for a cart at a seat one station on the log
// claims (Core has applied its log to row 7 of era 1) names, in that
// station's copy, the row the count was declared at (row 7 for a count made at
// Core, the line's own row 9 for the line count at its row), with no stream
// fence (CS41). A copy names no row, and keeps the fence an older Edge's
// fencedCount reads, where the count stands at no row the wire carries: a seat
// two stations claim, a station Core has not seen on the log (declared at era
// 0, row 0), and the line count at a row Core does not count the station from
// its log at (below its cutover row), which is written as stated.
func TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)
	const loaded = `{"items":[{"catid":"PART-A","qty":40}]}`
	release := func(n int) func(t *testing.T, bin *bins.Bin, station string) error {
		return func(t *testing.T, bin *bins.Bin, _ string) error {
			order := createTestOrder(t, db, sd.StorageNode.ID)
			claimBinForTest(t, db, bin.ID, order.ID)
			return manifest.SyncOrClearForReleased(bin.ID, order.ID, &n, protocol.DispositionReleasePartial, "operator")
		}
	}
	claim := func(sync bool) func(t *testing.T, bin *bins.Bin, station string) error {
		return func(t *testing.T, bin *bins.Bin, _ string) error {
			order := createAskingTestOrder(t, db, sd.LineNode.ID)
			testdb.ReserveBin(t, db, order.ID, bin.ID)
			if sync {
				return manifest.SyncUOPAndClaim(bin.ID, order.ID, 12)
			}
			return manifest.ClearAndClaim(bin.ID, order.ID)
		}
	}
	for _, c := range []struct {
		name string
		door func(t *testing.T, bin *bins.Bin, station string) error
		row  int64 // the row the station's copy names
	}{
		{"a person's count at the bins page", func(t *testing.T, bin *bins.Bin, _ string) error {
			_, err := binSvc.RecordCount(bin, 25, "operator-under-test")
			return err
		}, 7},
		{"a person's load", func(t *testing.T, bin *bins.Bin, _ string) error {
			_, err := manifest.SetForProduction(bin.ID, loaded, "PART-A", 40, protocol.DeclaredByPerson)
			return err
		}, 7},
		{"a press finishing the cart", func(t *testing.T, bin *bins.Bin, _ string) error {
			return manifest.RecordProducedBin(bin.ID, loaded, "PART-A", 40, "", nil, nil)
		}, 7},
		{"a person's clear", func(t *testing.T, bin *bins.Bin, _ string) error {
			_, err := manifest.ClearForReuse(bin.ID, nil, protocol.DeclaredByPerson)
			return err
		}, 7},
		{"a dispatch claim that sets the count", claim(true), 7},
		{"a dispatch claim that clears the cart", claim(false), 7},
		{"a release of part of the cart", release(10), 7},
		{"a release of the whole cart", release(0), 7},
		{"the line count at its row", func(t *testing.T, bin *bins.Bin, station string) error {
			_, err := binSvc.RecordCountAtLogRow(bin, 30, "edge-operator", &LogAnchor{Station: station, Era: 1, ID: 9}, nil)
			return err
		}, 9},
	} {
		t.Run(c.name, func(t *testing.T) {
			label := strings.ToUpper(strings.NewReplacer("'", "", " ", "-").Replace(c.name))
			station := "edge-row-" + strings.ToLower(label) + ".line"
			seat := ownedSeat(t, db, "ROW-"+label, station)
			setApplied(t, db, station, 1, 7)
			bin := createTestBin(t, db, seat.ID, "BIN-ROW-"+label, "PART-A", 30)
			testutil.MustNoErr(t, c.door(t, placedBinAt(t, db, bin.ID), station), c.name)
			if got := declaredAt(t, db, bin.ID, station, c.row); len(got) == 0 {
				t.Fatalf("%s was not declared at %s's row 1/%d: %v declared", c.name, station, c.row,
					declaredAt(t, db, bin.ID, station, 0))
			}
			copies := fencedTo(t, db, bin.ID)
			adj, ok := copies[station]
			if len(copies) != 1 || !ok {
				t.Fatalf("%s was announced to %v, want %s alone", c.name, slices.Sorted(maps.Keys(copies)), station)
			}
			if adj.LogEra != 1 || adj.LogID != c.row {
				t.Errorf("%s's copy to %s names row %d/%d, want 1/%d: its declaration's row",
					c.name, station, adj.LogEra, adj.LogID, c.row)
			}
			if adj.AsOfNet != nil || adj.AsOfSeq != nil || adj.AsOfStation != "" {
				t.Errorf("%s's copy to %s carries a stream fence (station %q), want none: a copy naming its row "+
					"is applied at it", c.name, station, adj.AsOfStation)
			}
		})
	}
	// noRowFenced fails unless adj, the copy to station, names no row and
	// carries station's fence.
	noRowFenced := func(t *testing.T, station string, adj protocol.UOPAdjustment) {
		t.Helper()
		if adj.LogEra != 0 || adj.LogID != 0 {
			t.Errorf("the copy to %s names row %d/%d, want none", station, adj.LogEra, adj.LogID)
		}
		if adj.AsOfNet == nil || adj.AsOfSeq == nil || adj.AsOfStation != station {
			t.Errorf("the copy to %s carries no fence of its stream (station %q), want one: it names no row",
				station, adj.AsOfStation)
		}
	}

	t.Run("a seat two stations on the log claim", func(t *testing.T) {
		const a, b = "edge-row-two-a.line", "edge-row-two-b.line"
		seat := ownedSeat(t, db, "ROW-TWO", a)
		claimSeatBeforeOneStation(t, db, "PROC-ROW-TWO-B", b, seat.Name)
		setApplied(t, db, a, 1, 7)
		setApplied(t, db, b, 1, 7)
		bin := createTestBin(t, db, seat.ID, "BIN-ROW-TWO", "PART-A", 30)
		_, err := binSvc.RecordCount(placedBinAt(t, db, bin.ID), 25, "operator-under-test")
		testutil.MustNoErr(t, err, "the count")
		copies := fencedTo(t, db, bin.ID)
		if len(copies) != 2 {
			t.Fatalf("the count was announced to %v, want both claimants", slices.Sorted(maps.Keys(copies)))
		}
		for st, adj := range copies {
			noRowFenced(t, st, adj)
		}
	})

	t.Run("a station Core has not seen on the log", func(t *testing.T) {
		const station = "edge-row-off.line"
		seat := ownedSeat(t, db, "ROW-OFF", station)
		bin := createTestBin(t, db, seat.ID, "BIN-ROW-OFF", "PART-A", 30)
		_, err := binSvc.RecordCount(placedBinAt(t, db, bin.ID), 25, "operator-under-test")
		testutil.MustNoErr(t, err, "the count")
		noRowFenced(t, station, fencedTo(t, db, bin.ID)[station])
	})

	t.Run("the line count at a row Core does not count the station from its log at", func(t *testing.T) {
		station, a := d35Station(t, db, binSvc, sd, "row-below-cutover", true,
			[]string{"draw", "draw", "draw", "draw", "cutover"}, 3, -1)
		_, err := binSvc.RecordCountAtLogRow(a, 30, "edge-operator", &LogAnchor{Station: station, Era: 1, ID: 3}, nil)
		testutil.MustNoErr(t, err, "the count")
		adj := fencedTo(t, db, a.ID)[station]
		if adj.NewRemaining != 30 {
			t.Errorf("the copy to %s says %d, want 30: the count is written as stated", station, adj.NewRemaining)
		}
		noRowFenced(t, station, adj)
	})
}
