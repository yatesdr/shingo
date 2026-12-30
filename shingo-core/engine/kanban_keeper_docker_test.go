//go:build docker

package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// The level keeper, end to end against a real database.
//
// These drive Tick() directly rather than waiting on the ticker: the cadence is
// not what is under test, the subtraction and the two edges are.

// mntFixture builds a kanban with `slots` free positions and one
// declared level, and returns the group id and bin type id.
func mntFixture(t *testing.T, db *store.DB, group string, slots int, typeCode string, want int) (int64, int64) {
	t.Helper()
	grpID, err := nodes.CreateGroup(db.DB, group)
	testutil.MustNoErr(t, err, "CreateGroup")
	testdb.MarkGroup(t, db, grpID)
	for i := 0; i < slots; i++ {
		n := &nodes.Node{
			Name: group + "-P" + string(rune('A'+i)), Enabled: true, ParentID: &grpID,
		}
		testutil.MustNoErr(t, db.CreateNode(n), "create position")
	}
	var btID int64
	testutil.MustNoErr(t, db.QueryRow(
		`INSERT INTO bin_types (code) VALUES ($1) RETURNING id`, typeCode).Scan(&btID), "bin type")

	testdb.KanbanKeeper(t, db, grpID, "test-core")
	testutil.MustNoErr(t, db.SetKanbanLevel(store.KanbanLevel{
		GroupNodeID: grpID, BinTypeID: btID, Want: want,
	}), "declare level")
	return grpID, btID
}

// mntOutsideEmpty stands one empty of a level's type on a plain node outside
// every group, so the keeper has a carrier it could source and asks. A type no
// empty outside the group can supply gets no ask
// (TestKanbanKeeper_MintsNoAskForATypeNothingOutsideCanSource).
func mntOutsideEmpty(t *testing.T, db *store.DB, btID int64, node string) int64 {
	t.Helper()
	n := &nodes.Node{Name: node, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(n), "create "+node)
	return landAt(t, db, btID, n.ID, node+"-EMPTY")
}

func mntState(t *testing.T, m *KanbanKeeper, group, typeCode string) KanbanLineState {
	t.Helper()
	for _, s := range m.Snapshot() {
		if s.GroupNode == group && s.BinTypeCode == typeCode {
			return s
		}
	}
	t.Fatalf("no snapshot row for %s/%s in %+v", group, typeCode, m.Snapshot())
	return KanbanLineState{}
}

// The subtraction chain, and that a second tick does not re-ask.
//
// RE-RUNNING MUST BE HARMLESS — that property is what buys the absence of a
// debounce, a warm-up and an in-memory below-since map. If a second tick asked
// again, the keeper would rebuild the 241-duplicates incident at a new grain
// within one minute.
func TestKanbanKeeper_SubtractsWhatItAlreadyAsked(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, simulator.New())
	_, btID := mntFixture(t, db, "MNT-STEADY", 4, "MNT-45x58", 2)
	mntOutsideEmpty(t, db, btID, "MNT-STEADY-MARKET")
	mntOutsideEmpty(t, db, btID, "MNT-STEADY-MARKET2")

	m := eng.KanbanKeeper()
	m.Tick(t.Context())

	st := mntState(t, m, "MNT-STEADY", "MNT-45x58")
	if st.Want != 2 || st.Resident != 0 {
		t.Fatalf("first tick: want=%d resident=%d, expected 2/0", st.Want, st.Resident)
	}
	if st.OriginID == "" {
		t.Fatal("first tick minted no episode despite a gap")
	}
	if st.Created != 2 {
		t.Fatalf("created=%d, want 2 — one ask per free typed slot, not one serial ask", st.Created)
	}

	// SECOND TICK: the asks it just made are now visible to CountLiveRootsByOrigin,
	// so the gap is closed by `asked` and nothing new is created.
	firstOrigin := st.OriginID
	m.Tick(t.Context())
	st = mntState(t, m, "MNT-STEADY", "MNT-45x58")
	if st.Asked != 2 {
		t.Errorf("asked=%d, want 2 — the keeper cannot see the orders it created", st.Asked)
	}
	if st.Created != 0 {
		t.Errorf("second tick created %d more asks; re-running must be harmless", st.Created)
	}
	if st.Gap > 0 {
		t.Errorf("gap=%d after asking, want <= 0", st.Gap)
	}
	if st.OriginID != firstOrigin {
		t.Errorf("episode re-minted: %s -> %s; the open-key index is the duplicate guard",
			firstOrigin, st.OriginID)
	}
}

// THE SETTLE EDGE. An episode closes only when the level is met AND nothing is
// outstanding. Closing on the rising edge alone re-opens the duplicate window.
func TestKanbanKeeper_ClosesOnTheSettleEdgeNotTheRisingEdge(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, simulator.New())
	grpID, btID := mntFixture(t, db, "MNT-SETTLE", 4, "MNT-SET", 1)
	mntOutsideEmpty(t, db, btID, "MNT-SETTLE-MARKET")

	m := eng.KanbanKeeper()
	m.Tick(t.Context())
	st := mntState(t, m, "MNT-SETTLE", "MNT-SET")
	if st.Created != 1 || st.OriginID == "" {
		t.Fatalf("setup: created=%d origin=%q, want one ask and an open episode", st.Created, st.OriginID)
	}
	origin := st.OriginID

	// A carrier ARRIVES — the level is met — but the ask is still live. The
	// rising edge is here and the episode must NOT close.
	children, err := db.ListChildNodes(grpID)
	testutil.MustNoErr(t, err, "list children")
	_, err = db.Exec(
		`INSERT INTO bins (bin_type_id, label, node_id, status) VALUES ($1,'MNT-SET-BIN-1',$2,'available')`,
		btID, children[0].ID)
	testutil.MustNoErr(t, err, "land a carrier")

	m.Tick(t.Context())
	st = mntState(t, m, "MNT-SETTLE", "MNT-SET")
	if st.Resident < 1 {
		t.Fatalf("resident=%d, want >= 1 — the fixture did not land a countable carrier", st.Resident)
	}
	if st.OriginID != origin {
		t.Fatalf("episode closed on the rising edge with an ask still live — that is the " +
			"duplicate window: level touches want, episode closes, level dips, a new origin " +
			"mints with a zero ask count and re-asks for carriers already coming")
	}

	// The ask goes terminal. NOW both conditions hold and the episode settles.
	_, err = db.Exec(`UPDATE orders SET status = $1 WHERE origin_id = $2`,
		string(protocol.StatusConfirmed), origin)
	testutil.MustNoErr(t, err, "terminalise the ask")

	m.Tick(t.Context())
	st = mntState(t, m, "MNT-SETTLE", "MNT-SET")
	if st.OriginID != "" {
		t.Errorf("episode still open after the level settled and the ask went terminal: %s", st.OriginID)
	}
	openNow, err := db.ListOpenEpisodesOfKind(protocol.EpisodeKindKanban)
	testutil.MustNoErr(t, err, "list open")
	for _, o := range openNow {
		if o.OriginID == origin {
			t.Errorf("episode %s is still open in the database", origin)
		}
	}
}

// CONFIG-WITHDRAWN closes as threshold_removed, not recovered. The need did not
// get its carriers — it stopped being watched.
func TestKanbanKeeper_ConfigWithdrawnClosesAsRemoved(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, simulator.New())
	grpID, btID := mntFixture(t, db, "MNT-WITHDRAW", 2, "MNT-WD", 1)

	m := eng.KanbanKeeper()
	m.Tick(t.Context())
	st := mntState(t, m, "MNT-WITHDRAW", "MNT-WD")
	origin := st.OriginID
	if origin == "" {
		t.Fatal("setup: no episode opened")
	}

	// The operator deletes the level line.
	testutil.MustNoErr(t, db.RemoveKanbanLevel(grpID, btID), "remove level")

	m.Tick(t.Context())
	openNow, err := db.ListOpenEpisodesOfKind(protocol.EpisodeKindKanban)
	testutil.MustNoErr(t, err, "list open")
	for _, o := range openNow {
		if o.OriginID == origin {
			t.Fatalf("episode %s survived its level being deleted", origin)
		}
	}
	var reason string
	testutil.MustNoErr(t, db.QueryRow(
		`SELECT close_reason FROM demand_origins WHERE origin_id = $1`, origin).Scan(&reason),
		"read close reason")
	if reason != protocol.CloseReasonThresholdRemoved {
		t.Errorf("close reason = %q, want %q — reporting a satisfied demand when somebody "+
			"deletes a level is the conflation claim_removed exists to prevent",
			reason, protocol.CloseReasonThresholdRemoved)
	}
}

// A kanban with no station is SKIPPED, not run. projectOrder no-ops on a blank
// StationID, so its asks would run on the floor and appear on no board anywhere —
// the phantom-order family.
func TestKanbanKeeper_RefusesAGroupWithNoStation(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, simulator.New())
	grpID, _ := mntFixture(t, db, "MNT-NOSTATION", 2, "MNT-NS", 1)
	// Written directly, bypassing the save-time rule that refuses it with supports.
	testdb.KanbanStation(t, db, grpID, "")

	m := eng.KanbanKeeper()
	m.Tick(t.Context())

	st := mntState(t, m, "MNT-NOSTATION", "MNT-NS")
	if st.Gap != 1 || st.Created != 0 || st.OriginID != "" || !strings.Contains(st.HeldBy, "no station") {
		t.Errorf("a stationless group's line = %+v; want its gap counted, nothing asked or open, and why on the card", st)
	}
	open, err := db.ListOpenEpisodesOfKind(protocol.EpisodeKindKanban)
	testutil.MustNoErr(t, err, "list open")
	if len(open) != 0 {
		t.Errorf("a stationless group minted %d episode(s); it must not run at all", len(open))
	}
}

// A group that declares no level is not the keeper's business at all, whatever
// its row says. This is the whole live-capability gate: no flag, just config.
func TestKanbanKeeper_IgnoresPlainGroups(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, simulator.New())
	plain, err := nodes.CreateGroup(db.DB, "MNT-PLAIN")
	testutil.MustNoErr(t, err, "plain group")
	testdb.MarkGroup(t, db, plain)
	noLevel, err := nodes.CreateGroup(db.DB, "MNT-ROW-NO-LEVEL")
	testutil.MustNoErr(t, err, "group with a row and no level")
	testdb.MarkGroup(t, db, noLevel)
	testdb.KanbanStation(t, db, noLevel, "test-core")

	m := eng.KanbanKeeper()
	m.Tick(t.Context())

	if len(m.Snapshot()) != 0 {
		t.Fatalf("an plain group produced snapshot rows: %+v", m.Snapshot())
	}
	open, err := db.ListOpenEpisodesOfKind(protocol.EpisodeKindKanban)
	testutil.MustNoErr(t, err, "list open")
	if len(open) != 0 {
		t.Errorf("an plain group minted %d episode(s)", len(open))
	}
}

// switchGroup sets a group's own switch, the group pop-up's In use, with the
// node save the pop-up's settings door uses.
func switchGroup(t *testing.T, db *store.DB, groupID int64, inUse bool) {
	t.Helper()
	g, err := db.GetNode(groupID)
	testutil.MustNoErr(t, err, "read the group")
	g.Enabled = inUse
	testutil.MustNoErr(t, db.UpdateNode(g), "switch the group")
}

// TestKanbanKeeper_AGroupNotInUseAsksAndMovesNothing: a kanban whose group is
// switched off gets no keeper ask (no line, no episode, no order) and no
// surplus move; switched back on, the same tick asks and moves. The keeper
// reads the group's own switch (the picture's Live).
func TestKanbanKeeper_AGroupNotInUseAsksAndMovesNothing(t *testing.T) {
	t.Parallel()
	t.Run("asks", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		eng := newTestEngine(t, db, simulator.New())
		grp, btID := mntFixture(t, db, "MNT-OFF", 4, "MNT-OFF-45", 2)
		mntOutsideEmpty(t, db, btID, "MNT-OFF-MARKET")
		mntOutsideEmpty(t, db, btID, "MNT-OFF-MARKET2")
		switchGroup(t, db, grp, false)

		m := eng.KanbanKeeper()
		m.Tick(t.Context())
		var asks int
		testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&asks), "count orders")
		open, err := db.ListOpenEpisodesOfKind(protocol.EpisodeKindKanban)
		testutil.MustNoErr(t, err, "list open")
		if len(m.Snapshot()) != 0 || asks != 0 || len(open) != 0 {
			t.Errorf("switched off: %d lines, %d orders, %d open episodes; want none", len(m.Snapshot()), asks, len(open))
		}

		switchGroup(t, db, grp, true)
		m.Tick(t.Context())
		if st := mntState(t, m, "MNT-OFF", "MNT-OFF-45"); st.Created != 2 {
			t.Errorf("switched on: created %d, want 2 (one ask per free typed slot)", st.Created)
		}
	})
	t.Run("moves", func(t *testing.T) {
		t.Parallel()
		r := newSurplusRig(t, 2)
		r.level(t, r.k, r.small, 1)
		over1 := r.stand(t, r.small)
		r.stand(t, r.small)
		r.level(t, r.k, r.totes, 1)
		switchGroup(t, r.db, r.k.ID, false)

		r.tick(t)
		if got := r.moves(t); len(got) != 0 {
			t.Fatalf("switched off: %d carts moved, want none", len(got))
		}
		switchGroup(t, r.db, r.k.ID, true)
		r.tick(t)
		if got := r.moves(t); len(got) != 1 || surplusCart(t, got[0]) != over1 {
			t.Errorf("switched on: moves %+v, want the oldest resident %d", got, over1)
		}
	})
}

// RESTART: the keeper holds no in-memory episode state, so a fresh KanbanKeeper
// over the same database must reach the identical conclusion and create nothing
// new. This is the whole restart-duplication class, tested by construction.
func TestKanbanKeeper_RestartMintsNoDuplicate(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, simulator.New())
	_, btID := mntFixture(t, db, "MNT-RESTART", 3, "MNT-RS", 2)
	mntOutsideEmpty(t, db, btID, "MNT-RESTART-MARKET")

	first := eng.KanbanKeeper()
	first.Tick(t.Context())
	before := mntState(t, first, "MNT-RESTART", "MNT-RS")
	if before.Created == 0 || before.OriginID == "" {
		t.Fatalf("setup: created=%d origin=%q", before.Created, before.OriginID)
	}

	// A brand-new keeper — the equivalent of a Core restart. It has never seen
	// this group and remembers nothing.
	restarted := NewKanbanKeeper(eng, func() time.Time { return time.Now().UTC() })
	restarted.Tick(t.Context())
	after := mntState(t, restarted, "MNT-RESTART", "MNT-RS")

	if after.OriginID != before.OriginID {
		t.Errorf("restart re-minted the episode: %s -> %s", before.OriginID, after.OriginID)
	}
	if after.Created != 0 {
		t.Errorf("restart created %d duplicate ask(s)", after.Created)
	}
	if after.Asked != before.Created {
		t.Errorf("restarted keeper counts asked=%d, first keeper created=%d — the subtraction "+
			"must be identical after a reboot", after.Asked, before.Created)
	}
	open, err := db.ListOpenEpisodesOfKind(protocol.EpisodeKindKanban)
	testutil.MustNoErr(t, err, "list open")
	if len(open) != 1 {
		t.Errorf("open kanban episodes = %d, want exactly 1 after a restart", len(open))
	}
}

// TestKanbanKeeper_AStopEndsTheLoopRead: the engine's stop, Run's ctx, ends a
// tick's loop read where it stands, so Engine.Stop does not wait the statement
// out. The read is held on a lock: a transaction holds order_bins, which of the
// tick's reads only the loop read takes, until the stop has come. A read the
// stop cannot end waits for the lock until the session's lock_timeout (3 s,
// store's DSN) and Run returns after it.
func TestKanbanKeeper_AStopEndsTheLoopRead(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	m := NewKanbanKeeper(newUnstartedEngine(t, db, simulator.New()), nil)
	m.interval = 10 * time.Millisecond

	hold, err := db.Begin()
	testutil.MustNoErr(t, err, "open the transaction that holds order_bins")
	defer hold.Rollback() //nolint:errcheck // the test's end lets it go
	_, err = hold.Exec(`LOCK TABLE order_bins IN ACCESS EXCLUSIVE MODE`)
	testutil.MustNoErr(t, err, "hold order_bins")

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		m.Run(ctx)
	}()
	testutil.AssertEventually(t, 5*time.Millisecond, 10*time.Second, func() bool {
		var waiting int
		testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%kanban_tree%'`).Scan(&waiting),
			"count the loop reads waiting on the lock")
		return waiting > 0
	})

	stopped := time.Now()
	stop()
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the keeper did not return in 10 s of its stop")
	}
	took := time.Since(stopped)
	t.Logf("the keeper returned %s after its stop", took)
	if took > time.Second {
		t.Fatalf("the keeper returned %s after its stop, with its loop read waiting: the stop did not end the read", took)
	}
}

// THE PARKED ASK SAYS WHY IN WORDS. The Kanbans "Waiting on" cell
// printed the engineer tag (finder-no-empty-of-type) and a Go duration string
// (11m3s). The ask is an order and already carries the operator sentence
// FormatQueueSentence wrote for it; the age is a duration like every other.
func TestKanbanKeeper_OldestAskSaysWhyInWords(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, simulator.New())
	_, btID := mntFixture(t, db, "MNT-WHY", 2, "MNT-WHY-T", 1)
	mntOutsideEmpty(t, db, btID, "MNT-WHY-MARKET")

	m := eng.KanbanKeeper()
	m.Tick(t.Context())
	origin := mntState(t, m, "MNT-WHY", "MNT-WHY-T").OriginID
	if origin == "" {
		t.Fatal("setup: the first tick opened no episode")
	}
	_, err := db.Exec(`UPDATE orders
		   SET queue_cause = 'finder-no-empty-of-type',
		       queue_reason = 'Waiting for an empty MNT-WHY-T carrier',
		       created_at = NOW() - INTERVAL '3 hours 5 minutes'
		 WHERE origin_id = $1`, origin)
	testutil.MustNoErr(t, err, "park the ask")

	m.Tick(t.Context())
	st := mntState(t, m, "MNT-WHY", "MNT-WHY-T")
	if st.OldestAskCause != "finder-no-empty-of-type" {
		t.Fatalf("oldest ask cause = %q, want finder-no-empty-of-type", st.OldestAskCause)
	}
	if st.OldestAskReason != "Waiting for an empty MNT-WHY-T carrier" {
		t.Errorf("oldest ask reason = %q, want the ask's own queue sentence", st.OldestAskReason)
	}
	// Was: Go's "3h5m0s" (time.Duration.String) — the "11m3s" on the page.
	if st.OldestAskAge != "3h 05m" {
		t.Errorf("oldest ask age = %q, want 3h 05m (the one duration ladder)", st.OldestAskAge)
	}
}

// TestKanbanKeeper_AsksNothingOfARemovedStation: a kanban whose station was
// removed (Remove station) makes no ask addressed to it: after the removal
// Core addresses nothing to the removed uid.
func TestKanbanKeeper_AsksNothingOfARemovedStation(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, simulator.New())
	const gone = "stn-kk-gone"
	_, err := db.EnrollEdge(gone, "Line G")
	testutil.MustNoErr(t, err, "enroll")
	grpID, btID := mntFixture(t, db, "MNT-GONE", 2, "MNT-GONE-45", 2)
	testdb.KanbanStation(t, db, grpID, gone)
	mntOutsideEmpty(t, db, btID, "MNT-GONE-MARKET")
	_, err = db.Exec(`UPDATE edge_registry SET status = 'stale' WHERE station_uid = $1`, gone)
	testutil.MustNoErr(t, err, "stale")
	testutil.MustNoErr(t, eng.NodeService().RemoveEdge(gone, "test"), "remove the station")

	eng.KanbanKeeper().Tick(t.Context())
	var asked int
	testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM orders WHERE station_uid = $1`, gone).Scan(&asked), "orders")
	if asked != 0 {
		t.Errorf("the keeper made %d asks addressed to the removed station, want none", asked)
	}
}

// TestKanbanKeeper_OneLaneKanbanAsksNoTopUpWhileAPullHoldsTheLane: today, on a
// one-lane kanban, the keeper asks no top-up while an empty pull is sent for the
// front cart (HeldBy "no available slot"), though the two front slots are free and
// an empty stands outside; after the lift it asks one, into the slot the cart
// left. Two checks hold it: the pull's dig-mode hold hides the lane
// (GroupSlotState.ChildrenUnlocked) and the burial guard refuses a slot in front
// of the claimed cart (GroupSlotState.StoreSlot). A top-up sent to wait at a
// spot during a pull flips this; an outbound pull hold alone leaves it green.
// MUTATION (verified): skip both checks: the keeper asks while the pull holds
// the lane. Either alone leaves this green.
func TestKanbanKeeper_OneLaneKanbanAsksNoTopUpWhileAPullHoldsTheLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sim := simulator.New()
	eng := newTestEngine(t, db, sim)
	grp, _, slots := oneLaneGroup(t, db, "KTU", 4)
	var btID int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ('KTU-45x58') RETURNING id`).Scan(&btID), "bin type")
	testdb.KanbanKeeper(t, db, grp.ID, "test-core")
	testutil.MustNoErr(t, db.SetKanbanLevel(store.KanbanLevel{GroupNodeID: grp.ID, BinTypeID: btID, Want: 3}), "level")
	landAt(t, db, btID, slots[2].ID, "KTU-C3")
	landAt(t, db, btID, slots[3].ID, "KTU-C4")
	line := &nodes.Node{Name: "KTU-LINE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(line), "line")
	asks := func() []*orders.Order {
		t.Helper()
		var out []*orders.Order
		rows, err := db.Query(`SELECT edge_uuid FROM orders WHERE edge_uuid LIKE 'core-mnt-%' ORDER BY id`)
		testutil.MustNoErr(t, err, "list asks")
		defer rows.Close()
		var uuids []string
		for rows.Next() {
			var u string
			testutil.MustNoErr(t, rows.Scan(&u), "scan ask")
			uuids = append(uuids, u)
		}
		for _, u := range uuids {
			out = append(out, testdb.RequireOrder(t, db, u))
		}
		return out
	}

	m := eng.KanbanKeeper()
	pullEmpty(eng, "ktu-pull", grp.Name, line.Name)
	pull := testdb.RequireOrder(t, db, "ktu-pull")
	if pull.VendorOrderID == "" || pull.SourceNode != slots[2].Name {
		t.Fatalf("setup: the pull was not sent for the front cart (vendor %q, source %q, cause %q)",
			pull.VendorOrderID, pull.SourceNode, pull.QueueCause)
	}
	// The outside empty arrives after the pull is sent, so the tick below is the
	// first that could ask.
	mntOutsideEmpty(t, db, btID, "KTU-MARKET")

	m.Tick(t.Context())
	st := mntState(t, m, "KTU-GRP", "KTU-45x58")
	if got := asks(); len(got) != 0 || st.Created != 0 {
		t.Fatalf("the keeper asked %d top-up(s) while the pull holds the lane (created %d), want none "+
			"today: if a top-up is now sent to wait at the waiting spot during a pull, invert this pin",
			len(got), st.Created)
	}
	if st.Gap < 1 || !strings.Contains(st.HeldBy, "no available slot") {
		t.Fatalf("gap %d, held by %q; want a gap held by the slot plan (\"no available slot\"): "+
			"otherwise the no-ask above is not the lane's", st.Gap, st.HeldBy)
	}

	liftFrontCart(t, sim, pull)
	m.Tick(t.Context())
	got := asks()
	if len(got) != 1 || got[0].DeliveryNode != slots[2].Name {
		var at []string
		for _, o := range got {
			at = append(at, o.DeliveryNode)
		}
		t.Fatalf("after the lift the keeper asked into %v, want one top-up into %s, the slot the cart left",
			at, slots[2].Name)
	}
}

// TestKanbanKeeper_OneLaneKanbanTopsUpOnceEverySentPullHasLifted: two pulls
// are sent together for the two carts of a one-lane kanban, the second in turn
// behind the first. The keeper asks no top-up while either cart is still to be
// lifted, and asks once the last has been. After the first lift the slot it
// left stands in front of the second pull's cart, which the burial guard keeps
// (GroupSlotState.StoreSlot); a store would be kept out of the lane at entry
// too, by the second pull's source hold (admission's source-hold arm).
// MUTATION (verified): skip the burial guard in GroupSlotState.StoreSlot; the
// keeper asks a top-up while both carts are still in the lane.
func TestKanbanKeeper_OneLaneKanbanTopsUpOnceEverySentPullHasLifted(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sim := simulator.New()
	eng := newTestEngine(t, db, sim)
	grp, _, slots := oneLaneGroup(t, db, "KTL", 4)
	var btID int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ('KTL-45x58') RETURNING id`).Scan(&btID), "bin type")
	testdb.KanbanKeeper(t, db, grp.ID, "test-core")
	testutil.MustNoErr(t, db.SetKanbanLevel(store.KanbanLevel{GroupNodeID: grp.ID, BinTypeID: btID, Want: 3}), "level")
	landAt(t, db, btID, slots[2].ID, "KTL-C3")
	landAt(t, db, btID, slots[3].ID, "KTL-C4")
	asked := func() int {
		t.Helper()
		var n int
		testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM orders WHERE edge_uuid LIKE 'core-mnt-%'`).Scan(&n), "count asks")
		return n
	}
	pulls := make([]*orders.Order, 2)
	for i := range pulls {
		line := &nodes.Node{Name: fmt.Sprintf("KTL-LINE-%d", i+1), Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(line), "line")
		uuid := fmt.Sprintf("ktl-pull-%d", i+1)
		pullEmpty(eng, uuid, grp.Name, line.Name)
		pulls[i] = testdb.RequireOrder(t, db, uuid)
		if pulls[i].VendorOrderID == "" || pulls[i].SourceNode != slots[2+i].Name {
			t.Fatalf("setup: pull %d was not sent for the cart at %s (vendor %q, source %q, cause %q)",
				i+1, slots[2+i].Name, pulls[i].VendorOrderID, pulls[i].SourceNode, pulls[i].QueueCause)
		}
	}
	mntOutsideEmpty(t, db, btID, "KTL-MARKET")
	m := eng.KanbanKeeper()

	m.Tick(t.Context())
	if n := asked(); n != 0 {
		t.Fatalf("the keeper asked %d top-up(s) while both sent pulls' carts are in the lane, want none", n)
	}
	liftFrontCart(t, sim, pulls[0])
	m.Tick(t.Context())
	if n := asked(); n != 0 {
		t.Fatalf("the keeper asked %d top-up(s) after the first lift, want none: the second pull's cart "+
			"is still to be lifted, and the slot the first left is in front of it", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(sim.BlocksForOrder(pulls[1].VendorOrderID)) < 2 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	liftFrontCart(t, sim, pulls[1])
	m.Tick(t.Context())
	if n := asked(); n < 1 {
		st := mntState(t, m, "KTL-GRP", "KTL-45x58")
		t.Fatalf("the keeper asked no top-up once both carts were lifted (gap %d, held by %q), want one",
			st.Gap, st.HeldBy)
	}
}
