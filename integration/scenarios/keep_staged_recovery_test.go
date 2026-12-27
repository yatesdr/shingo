// A keep-staged cell recovering by itself after a cancelled changeover. The
// cell runs style A with an A spare on its spot; a changeover to B (another
// part, carrier and market) is cancelled at one moment of the spot's handover,
// then nobody touches anything. After that an operator REQUEST for A must run
// a normal A swap (or fill a line the cancel left empty), the level keeper's
// next ask must run the fast swap from a standing A spare, and at the end one
// A spare is on the spot or coming, nothing of B is in flight or waiting, no
// lane is held and every B bin is back in B's market. Core's real engine on
// the fleet simulator and the Edge's real engine talk over the Bus.
//
//go:build docker

package scenarios

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/integration/harness"
	"shingo/protocol"
	"shingo/protocol/clock"

	coreconfig "shingocore/config"
	"shingocore/dispatch"
	coreengine "shingocore/engine"
	corestore "shingocore/store"
	corebins "shingocore/store/bins"
	corenodes "shingocore/store/nodes"
	coreorders "shingocore/store/orders"
	corepayloads "shingocore/store/payloads"
	coreplantclaims "shingocore/store/plantclaims"
	coreharness "shingocore/testharness"

	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	"shingoedge/logship"
	edgemessaging "shingoedge/messaging"
	"shingoedge/store/catalog"
	"shingoedge/store/processes"
	edgeharness "shingoedge/testharness"
)

// ── the level keeper's ticker ────────────────────────────────────────────────
//
// The level keeper (sweepCellLevels) is unexported, reached only from the
// demand reconciler's loop on a 60s ticker. Each cell builds its Edge with a
// DemandReconcileClock of its own (kickClock), whose one ticker the test fires.
// The loop and the sweep it runs are the production ones. The clock is the
// cell's, not the process default, so cells share no clock and may run side by
// side.

type kickTicker struct{ c chan time.Time }

func (k *kickTicker) C() <-chan time.Time { return k.c }
func (k *kickTicker) Stop()               {}
func (k *kickTicker) Reset(time.Duration) {}

// kickClock is one Edge's demand reconciler clock: the real clock, except that
// the loop's ticker is handed to took, for the test to fire.
type kickClock struct {
	clock.Clock
	took chan *kickTicker
}

func newKickClock() *kickClock {
	return &kickClock{Clock: clock.Real(), took: make(chan *kickTicker, 1)}
}

func (k *kickClock) NewTicker(time.Duration) clock.Ticker {
	kt := &kickTicker{c: make(chan time.Time)}
	k.took <- kt
	return kt
}

// ── a tap's wait for Core ────────────────────────────────────────────────────

// tapWait is the clock a cell's Edge waits on for Core's answer. The wait of a
// tap the scenario carries (harness.Tap) ends when the scenario ends it
// (runOut), or after a minute, and never because the machine was slow. Every
// other wait is the real one.
type tapWait struct {
	clock.Clock
	mu      sync.Mutex
	waiting []chan time.Time
}

func newTapWait() *tapWait { return &tapWait{Clock: clock.Real()} }

func (w *tapWait) After(d time.Duration) <-chan time.Time {
	if d <= 0 || !harness.InTap() {
		return w.Clock.After(d)
	}
	ch := make(chan time.Time, 1)
	time.AfterFunc(time.Minute, func() { endWait(ch) })
	w.mu.Lock()
	defer w.mu.Unlock()
	w.waiting = append(w.waiting, ch)
	return ch
}

// runOut ends every wait begun so far.
func (w *tapWait) runOut() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, ch := range w.waiting {
		endWait(ch)
	}
	w.waiting = nil
}

func endWait(wait chan time.Time) {
	select {
	case wait <- time.Time{}:
	default: // ended already
	}
}

// ── the cell ────────────────────────────────────────────────────────────────

const (
	ksrLine   = "KSR-LINE"
	ksrSpot   = "KSR-SPOT"
	ksrDest   = "KSR-DEST"
	ksrOutStg = "KSR-OUTSTG"
	ksrMktA   = "KSR-MKT-A"
	ksrMktB   = "KSR-MKT-B"
	ksrPartA  = "KSR-PA"
	ksrPartB  = "KSR-PB"
	ksrPartC  = "KSR-PC"   // the blocker in B's lane (case e)
	ksrDeck   = "KSR-DECK" // a press's paired position (plain press cells)
	ksrPair   = "KSR-PAIR" // a sequential line's partner position (pair cells)

	// home cells: each part's pinned home on the cell's loader.
	ksrHomeA = "KSR-HOME-A1"
	ksrHomeB = "KSR-HOME-B1"
)

// ksrCell is one keep-staged cell, Core and Edge, on style A with an A spare
// on the spot. Each style has its own part, its own carrier type and its own
// market, so "a B bin" is a bin of B's carrier type and "B's source" is B's
// market.
type ksrCell struct {
	t    *testing.T
	core kscCore
	// side is Core's composition around core's engine (testharness.NewCore),
	// from sideOpts: a plant's Core runs on while its Edge restarts.
	side     *coreharness.Core
	sideOpts []coreharness.CoreOption
	edge     *edgeharness.Edge
	bus      *harness.Bus
	// ship is the Edge's station log shipper on a counted cell (shipLog), nil
	// on the others: each settle ships what the log holds past Core's row.
	ship      *logship.Shipper
	kick      *kickTicker
	taps      *tapWait
	role      protocol.ClaimRole
	mode      protocol.SwapMode
	processID int64
	nodeID    int64
	styleA    int64
	styleB    int64
	claimA    int64
	// pair cells only: the partner position's process node and A claim.
	pairID     int64
	pairClaimA int64

	typeA, typeB *corebins.BinType
	mktA, mktB   *corenodes.Node
	laneB        *corenodes.Node // case e only
	robot        int
	robots       map[string]string // vendor order -> robot

	// case e only: the fleet reports its robots' decks, so Core's carried-bin
	// watch can read the jack of the robot carrying the blocker.
	deck *deckFleet
	dig  ksrDig
	// heldBlocker: case e-held only. No claim names the blocker's part; its own
	// leg stores it (caseEStore) wherever the dwell put it, which the end checks
	// leave to caseEStore.
	heldBlocker bool
	// disp, when set, is the disposition swap releases with (the release
	// modal's choice); unset, a plain release.
	disp *edgeengine.ReleaseDisposition
}

// ksrDig is what case e's moment saw at the cancel: the dig leg carrying the
// blocker, its robot, its parent and every child.
type ksrDig struct {
	child    *coreorders.Order
	robot    string
	parentID int64
	blocker  int64
	kids     []*coreorders.Order
}

// startKsrCoreOnDeck is startKeepStagedCore with a fleet that lists robots and
// their decks (deckFleet): the real engine and simulator, and a robot report
// the scenario sets.
func startKsrCoreOnDeck(t *testing.T, fl *deckFleet) kscCore {
	t.Helper()
	db := coreharness.OpenDB(t)
	cfg := coreconfig.Defaults()
	cfg.Messaging.StationID = "core"
	eng := coreengine.New(coreengine.Config{AppConfig: cfg, DB: db, Fleet: fl, LogFunc: t.Logf})
	eng.Start()
	t.Cleanup(eng.Stop)
	return kscCore{eng: eng, sim: fl.SimulatorBackend}
}

type ksrOpts struct {
	role protocol.ClaimRole
	mode protocol.SwapMode
	// buriedB stocks B's market as one lane: the only B bin behind a
	// blocker, so B's refill is a dig.
	buriedB bool
	// claimC: some line's consume claim sources the blocker's part (C) from
	// B's market, so a carried blocker has a declared place to go back to.
	claimC bool
	// plain: the claims do not keep a staged spare.
	plain bool
	// pair: a sequential line of two positions, the line and its partner
	// (KSR-PAIR), each holding an A bin; the line pulls from KSR-LINE.
	pair bool
	// strayEmptyB: the spot holds an unstamped empty of B's carrier instead of
	// A's spare, which the consume claims judge wrong and B's part may ride.
	strayEmptyB bool
	// mirror: the Edge's claims reach Core's mirror over the wire, as in the
	// plant. The buried cases and a cell that keeps a spot always have it:
	// Core reads there the home of a bin taken off the spot
	// (dispatch.Dispatcher.TakeHome).
	mirror bool
	// episodes: the Edge's demand episodes reach Core over the wire, as in the
	// plant. With the mirror they are what Core reads before it fetches for a
	// vacant paired position (store FedInboundSource).
	episodes bool
	// flipped: every press-index claim of both styles has the index robot
	// fetch the replacement (refill_by Robot 2): R1 only takes the press's
	// bin away, R2 indexes forward and then refills the paired position.
	flipped bool
	// modeB is style B's swap mode, for a changeover across modes (B a press,
	// A not, or the reverse). Blank is A's mode. A press on either side gets
	// the paired position's node.
	modeB protocol.SwapMode
	// sameB: style B claims what A claims (A's part, carrier and market), so
	// a changeover from A to B leaves the line's claim Unchanged.
	sameB bool
	// dryA: A's market is stocked with nothing, so the line's source is dry
	// until a case lands stock in it.
	dryA bool
	// bareSpot: no spare is parked on the spot. A plain cell's spot is the
	// inbound staging of every mode, and a two-robot or single-robot supply
	// stages its carrier there.
	bareSpot bool
	// counted: the Edge's station log (its draws and its production ticks)
	// and its claims reach Core over the wire, as the CATID cell routes them
	// (w6Cell.wireBus): the log goes as the shipper's pages (ksrCell.ship).
	counted bool
	// dropB: style B claims nothing at the line, so a changeover to B drops
	// it (its bin goes and nothing replaces it), and A's claim marks the line
	// for a tool change, so the cutover waits for the line to be clear.
	dropB bool
	// loopA: A's outbound destination is A's market, the place its inbound
	// source fetches from, so a swap's removal takes the line's bin back where
	// the refill comes from; and the market holds an A bin on every slot but
	// freeA of them.
	loopA bool
	freeA int
	// home: each style's inbound source and outbound destination is its part's
	// pinned home on one dedicated-positions loader (KSR-LOADER, produce,
	// operator-driven): KSR-HOME-A1 holding a full of A unless bareHomeA, and
	// KSR-HOME-B1 a full of B. The markets stand unused. extraHomesA more homes
	// pinned to A's part (KSR-HOME-A2...) stand empty; buffers is the loader's
	// buffer slots (KSR-BUF-1...), the first heldBuffers of them holding an empty
	// of A's carrier.
	home        bool
	bareHomeA   bool
	extraHomesA int
	buffers     int
	heldBuffers int
	// stagedAtHome (with home): each claim's inbound staging is its part's home
	// too, and it names no outbound staging: a two-robot swap with no staging
	// hop, its supply waiting at the home's full.
	stagedAtHome bool
	// nodeList: Core answers the Edge's node-list request, and the cell asks
	// once after it registers, as a booting Edge does, so the Edge holds Core's
	// node list (its names, groups and loaders).
	nodeList bool
}

func newKsrCell(t *testing.T, o ksrOpts) *ksrCell {
	t.Helper()
	c := &ksrCell{t: t, role: o.role, mode: o.mode, robots: map[string]string{},
		heldBlocker: o.buriedB && !o.claimC}
	if o.buriedB {
		c.deck = newDeckFleet()
		c.core = startKsrCoreOnDeck(t, c.deck)
	} else {
		c.core = startKeepStagedCore(t)
	}
	coreDB := c.core.eng.DB()
	produce := o.role == protocol.ClaimRoleProduce

	stor, err := coreDB.GetNodeTypeByCode("STOR")
	if err != nil {
		stor = &corenodes.NodeType{Code: "STOR", Name: "Storage Slot"}
		mustNil(t, coreDB.CreateNodeType(stor), "STOR type")
	}
	ngrp, err := coreDB.GetNodeTypeByCode("NGRP")
	mustNil(t, err, "NGRP type")
	node := func(n *corenodes.Node) *corenodes.Node {
		n.Enabled = true
		mustNil(t, coreDB.CreateNode(n), "node "+n.Name)
		return n
	}
	line := node(&corenodes.Node{Name: ksrLine})
	spot := node(&corenodes.Node{Name: ksrSpot})
	node(&corenodes.Node{Name: ksrOutStg})
	var deck, pair *corenodes.Node
	if o.pair {
		pair = node(&corenodes.Node{Name: ksrPair})
	}
	if o.mode == protocol.SwapModeTwoRobotPressIndex || o.modeB == protocol.SwapModeTwoRobotPressIndex {
		deck = node(&corenodes.Node{Name: ksrDeck})
	}
	// The outbound destination is a group of slots: each swap's evac leaves a
	// bin there.
	dest := node(&corenodes.Node{Name: ksrDest, IsSynthetic: true, NodeTypeID: &ngrp.ID})
	c.mktA = node(&corenodes.Node{Name: ksrMktA, IsSynthetic: true, NodeTypeID: &ngrp.ID})
	c.mktB = node(&corenodes.Node{Name: ksrMktB, IsSynthetic: true, NodeTypeID: &ngrp.ID})
	slotsOf := func(mkt *corenodes.Node, n int) []*corenodes.Node {
		var out []*corenodes.Node
		for i := 1; i <= n; i++ {
			out = append(out, node(&corenodes.Node{
				Name: fmt.Sprintf("%s-%d", mkt.Name, i), ParentID: &mkt.ID, NodeTypeID: &stor.ID,
			}))
		}
		return out
	}
	slotsA := slotsOf(c.mktA, 8)
	slotsOf(dest, 6)

	c.typeA = &corebins.BinType{Code: "KSR-TA"}
	c.typeB = &corebins.BinType{Code: "KSR-TB"}
	mustNil(t, coreDB.CreateBinType(c.typeA), "bin type A")
	mustNil(t, coreDB.CreateBinType(c.typeB), "bin type B")
	for _, p := range []struct {
		code string
		bt   *corebins.BinType
	}{{ksrPartA, c.typeA}, {ksrPartB, c.typeB}, {ksrPartC, c.typeB}} {
		pl := &corepayloads.Payload{Code: p.code, UOPCapacity: 40}
		mustNil(t, coreDB.CreatePayload(pl), "payload "+p.code)
		mustNil(t, coreDB.SetPayloadBinTypes(pl.ID, []int64{p.bt.ID}), "carrier rule "+p.code)
	}
	// stock is a bin a market or the spot holds: full of the style's part for
	// a consume cell, an empty of the style's carrier for a produce cell.
	stock := func(label, part string, bt *corebins.BinType, at *corenodes.Node) *corebins.Bin {
		b := &corebins.Bin{BinTypeID: bt.ID, Label: label, NodeID: &at.ID, Status: "available"}
		mustNil(t, coreDB.CreateBin(b), "bin "+label)
		if !produce || part == ksrPartC {
			mustNil(t, coreDB.SetBinManifest(b.ID, `{"items":[]}`, part, 40), "manifest "+label)
			mustNil(t, coreDB.ConfirmBinManifest(b.ID, ""), "confirm "+label)
		}
		return b
	}
	// The line holds A's bin: being drawn down on a consume cell, being filled
	// on a produce cell. Either way it carries A's part.
	lb := &corebins.Bin{BinTypeID: c.typeA.ID, Label: "KSR-LINE-BIN", NodeID: &line.ID, Status: "available"}
	mustNil(t, coreDB.CreateBin(lb), "line bin")
	mustNil(t, coreDB.SetBinManifest(lb.ID, `{"items":[]}`, ksrPartA, 40), "line manifest")
	mustNil(t, coreDB.ConfirmBinManifest(lb.ID, ""), "line confirm")

	if o.strayEmptyB {
		stray := &corebins.Bin{BinTypeID: c.typeB.ID, Label: "KSR-STRAY", NodeID: &spot.ID, Status: "available"}
		mustNil(t, coreDB.CreateBin(stray), "stray empty")
	} else if !o.bareSpot {
		stock("KSR-A-SPARE", ksrPartA, c.typeA, spot)
	}
	if o.pair {
		stock("KSR-PAIR-BIN", ksrPartA, c.typeA, pair)
	}
	if o.mode == protocol.SwapModeTwoRobotPressIndex && !o.plain {
		// A running press holds its next bin on deck, as the line holds its
		// own: the swap indexes it forward and refills the deck behind it.
		stock("KSR-A-DECK", ksrPartA, c.typeA, deck)
	}
	stockedA := 4
	if o.loopA {
		stockedA = len(slotsA) - o.freeA
	}
	for i := 0; i < stockedA && !o.dryA; i++ {
		stock(fmt.Sprintf("KSR-A%d", i+1), ksrPartA, c.typeA, slotsA[i])
	}
	if o.home {
		// The loader's members are stations with no parent, as a plant's
		// positions are; a buffer pins no part.
		loader, err := coreDB.CreateLoader(corestore.Loader{Name: "KSR-LOADER", Role: string(protocol.ClaimRoleProduce),
			Layout: protocol.LoaderLayoutDedicatedPositions, Replenishment: protocol.LoaderReplenishmentOperator})
		mustNil(t, err, "the loader")
		member := func(name, part, kind string) *corenodes.Node {
			n := node(&corenodes.Node{Name: name})
			mustNil(t, coreDB.UpsertLoaderHome(corestore.LoaderHome{LoaderID: loader, PositionNodeID: n.ID,
				PayloadCode: part, Kind: kind}), "loader member "+name)
			return n
		}
		homeA := member(ksrHomeA, ksrPartA, protocol.LoaderHomeKindHome)
		for i := 2; i <= 1+o.extraHomesA; i++ {
			member(fmt.Sprintf("KSR-HOME-A%d", i), ksrPartA, protocol.LoaderHomeKindHome)
		}
		homeB := member(ksrHomeB, ksrPartB, protocol.LoaderHomeKindHome)
		for i := 1; i <= o.buffers; i++ {
			buf := member(fmt.Sprintf("KSR-BUF-%d", i), "", protocol.LoaderHomeKindBuffer)
			if i <= o.heldBuffers {
				empty := &corebins.Bin{BinTypeID: c.typeA.ID, Label: fmt.Sprintf("KSR-BUF-EMPTY-%d", i), NodeID: &buf.ID,
					Status: "available"}
				mustNil(t, coreDB.CreateBin(empty), "an empty in "+buf.Name)
			}
		}
		if !o.bareHomeA {
			stock("KSR-HOME-A-FULL", ksrPartA, c.typeA, homeA)
		}
		stock("KSR-HOME-B-FULL", ksrPartB, c.typeB, homeB)
	}
	if o.buriedB {
		// B's market is one lane two deep: the blocker (another part, B's
		// carrier) at the mouth, the only B bin behind it, and a free slot
		// outside the lane for the dig to park the blocker in.
		lane, err := coreDB.GetNodeTypeByCode("LANE")
		mustNil(t, err, "LANE type")
		// A lane is never without a waiting spot: its group gets one first.
		mustNil(t, coreDB.SetNodeProperty(c.mktB.ID, "group_wait_points", ksrMktB+"-WAIT"), "B's waiting spot")
		c.laneB = node(&corenodes.Node{Name: ksrMktB + "-L1", NodeTypeID: &lane.ID, ParentID: &c.mktB.ID, IsSynthetic: true})
		var deep []*corenodes.Node
		for d := 1; d <= 2; d++ {
			depth := d
			deep = append(deep, node(&corenodes.Node{
				Name: fmt.Sprintf("%s-L1-S%d", ksrMktB, d), ParentID: &c.laneB.ID, Depth: &depth,
			}))
		}
		node(&corenodes.Node{Name: ksrMktB + "-SHUF", ParentID: &c.mktB.ID})
		stock("KSR-C-BLOCKER", ksrPartC, c.typeB, deep[0])
		stock("KSR-B1", ksrPartB, c.typeB, deep[1])
		if o.mode == protocol.SwapModeTwoRobotPressIndex {
			// A press changing over carrier type sends each of its positions
			// its own B bin from B's market, ahead of the spot's refill. Two
			// reachable ones for them, so the spot's refill is the dig.
			for i, slot := range slotsOf(c.mktB, 2) {
				stock(fmt.Sprintf("KSR-B-POS%d", i+1), ksrPartB, c.typeB, slot)
			}
		}
	} else {
		slotsB := slotsOf(c.mktB, 6)
		for i := 0; i < 3; i++ {
			stock(fmt.Sprintf("KSR-B%d", i+1), ksrPartB, c.typeB, slotsB[i])
		}
	}

	// ── Edge ──
	kicks := newKickClock()
	c.taps = newTapWait()
	c.edge = edgeharness.NewEdge(t, "edge.test", func(ec *edgeengine.Config) {
		ec.DemandReconcileClock, ec.AskClock = kicks, c.taps
	})
	// The level keeper's loop has started on its own goroutine: wait for its
	// ticker.
	select {
	case c.kick = <-kicks.took:
	case <-time.After(2 * time.Second):
		t.Fatal("the demand reconciler never took its ticker")
	}
	edge := c.edge
	// The catalog Core would sync: the produce level is the part's capacity.
	for i, code := range []string{ksrPartA, ksrPartB} {
		mustNil(t, edge.DB.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: int64(i + 1), Name: code, Code: code, UOPCapacity: 40}),
			"catalog "+code)
	}
	// And the part-to-carrier list Core sends with the node list, read from
	// Core's own rows: an empty on the spot is judged against it.
	pairs, err := coreDB.ListPayloadBinTypeMappings()
	mustNil(t, err, "carrier list")
	var carriers []protocol.PayloadBinTypeInfo
	for _, p := range pairs {
		carriers = append(carriers, protocol.PayloadBinTypeInfo{PayloadCode: p[0], BinTypeCode: p[1]})
	}
	edge.Engine.SetPayloadBinTypes(carriers)
	c.processID, err = edge.DB.CreateProcess("KSR-PROC", "keep-staged recovery", "", "", false)
	mustNil(t, err, "process")
	c.nodeID, err = edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID: c.processID, CoreNodeName: ksrLine, Code: "KSR1", Name: ksrLine, Sequence: 1, Enabled: true,
	})
	mustNil(t, err, "process node")
	_, err = edge.DB.EnsureProcessNodeRuntime(c.nodeID)
	mustNil(t, err, "runtime")
	positions := []string{ksrLine}
	if o.pair {
		c.pairID, err = edge.DB.CreateProcessNode(processes.NodeInput{
			ProcessID: c.processID, CoreNodeName: ksrPair, Code: "KSR2", Name: ksrPair, Sequence: 2, Enabled: true,
		})
		mustNil(t, err, "partner process node")
		_, err = edge.DB.EnsureProcessNodeRuntime(c.pairID)
		mustNil(t, err, "partner runtime")
		positions = append(positions, ksrPair)
	}
	c.styleA, err = edge.DB.CreateStyle("KSR-A", "", c.processID)
	mustNil(t, err, "style A")
	c.styleB, err = edge.DB.CreateStyle("KSR-B", "", c.processID)
	mustNil(t, err, "style B")
	mustNil(t, edge.DB.SetActiveStyle(c.processID, &c.styleA), "active style")
	partB, mktB := ksrPartB, ksrMktB
	if o.sameB {
		partB, mktB = ksrPartA, ksrMktA
	}
	for _, pos := range positions {
		for _, s := range []struct {
			style      int64
			part, mkt  string
			claimIDOut *int64
			mode       protocol.SwapMode
		}{{c.styleA, ksrPartA, ksrMktA, &c.claimA, o.mode}, {c.styleB, partB, mktB, nil, cmp.Or(o.modeB, o.mode)}} {
			if o.dropB && pos == ksrLine && s.style == c.styleB {
				continue
			}
			in := processes.NodeClaimInput{
				StyleID: s.style, CoreNodeName: pos, Role: o.role, SwapMode: s.mode,
				PayloadCode: s.part, UOPCapacity: 40, ReorderPoint: 10,
				InboundSource: s.mkt, InboundStaging: ksrSpot, OutboundStaging: ksrOutStg,
				OutboundDestination: ksrDest, KeepStagedNode: domain.Ptr(""), AutoReorder: domain.Ptr(true),
			}
			if o.dropB && pos == ksrLine {
				in.ChangeoverEvacNodes = domain.Ptr([]string{ksrLine})
			}
			if o.loopA && s.style == c.styleA {
				in.OutboundDestination = ksrMktA
			}
			if o.home {
				in.InboundSource, in.OutboundDestination = ksrHomeA, ksrHomeA
				if s.style == c.styleB {
					in.InboundSource, in.OutboundDestination = ksrHomeB, ksrHomeB
				}
				if o.stagedAtHome {
					in.InboundStaging, in.OutboundStaging = in.InboundSource, ""
				}
			}
			if !o.plain {
				// The spot is the keep-staged node, and the claim's inbound staging
				// in every mode (claimrules.KeptSpotRefused): the two staging modes
				// wait under the spare there; the other two fetch from it.
				in.KeepStagedNode = domain.Ptr(ksrSpot)
				// A sequential cell, unless pair, is a one-node line: its changeover
				// is one leg at the line that waits, lifts, drops at the outbound
				// and fetches its carrier from the spot.
			}
			if s.mode == protocol.SwapModeTwoRobotPressIndex {
				in.PairedCoreNode = ksrDeck
				if o.flipped {
					in.RefillBy = domain.Ptr(protocol.RefillByIndexRobot)
				}
			}
			if o.pair {
				in.PairedCoreNode = map[string]string{ksrLine: ksrPair, ksrPair: ksrLine}[pos]
			}
			id, err := edge.DB.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
			mustNil(t, err, "claim "+s.part+" at "+pos)
			switch {
			case s.claimIDOut == nil:
			case pos == ksrLine:
				*s.claimIDOut = id
			default:
				c.pairClaimA = id
			}
		}
	}
	// Mid-run, nowhere near the level: the keeper asks for nothing until a
	// case sets the level breached.
	mustNil(t, edge.DB.SetProcessNodeRuntime(c.nodeID, &c.claimA, c.unbreached()), "runtime claim")
	if o.pair {
		mustNil(t, edge.DB.SetProcessNodeRuntime(c.pairID, &c.pairClaimA, c.unbreached()), "partner runtime claim")
		mustNil(t, edge.DB.SetActivePull(c.nodeID, true), "the line pulls from KSR-LINE")
		mustNil(t, edge.DB.SetActivePull(c.pairID, false), "KSR-PAIR stands by")
	}

	// Core's tables as main builds them, less what this cell leaves out: the
	// redirect, every subject but these (its Edge also sends demand origins,
	// routed only with episodes) and every hook but the bins feed's (FeedHooks:
	// the Edge's bins come on Core's own feed).
	routes := []string{
		protocol.TypeOrderRequest, protocol.TypeComplexOrderRequest, protocol.TypeOrderCancel, protocol.TypeOrderReceipt,
		protocol.TypeOrderRelease,
		// A produce release ships its count as an ingest, as the plant's router
		// takes it (cmd/shingocore/routers.go).
		protocol.TypeOrderIngest,
		// The Edge registers as a plant's does, so Core addresses it by the
		// schema version it reports (service/bin_landing.go: a landing, not the
		// legacy Bound).
		protocol.SubjectEdgeRegister,
		protocol.SubjectEdgeAsk,
		protocol.SubjectOrderStatusRequest,
	}
	o.mirror = o.mirror || o.buriedB || !o.plain
	if o.mirror || o.counted {
		// The Edge's claims reach Core's mirror as in the plant: the publisher's
		// report over the wire. The cancel-return policy and the take-home read
		// that mirror.
		routes = append(routes, protocol.SubjectPlantClaims)
	}
	if o.counted {
		// The station log, which Core counts the carts from: the Edge sends
		// no bin deltas and no production ticks.
		routes = append(routes, protocol.SubjectLogPage)
		c.ship = shipLog(t, edge.Engine, edge.DB, "edge.test")
	}
	if o.episodes {
		routes = append(routes, protocol.SubjectDemandOrigin)
	}
	routes = append(routes, protocol.SubjectBinsWatch, protocol.SubjectEdgeHeartbeat)
	if o.nodeList {
		routes = append(routes, protocol.SubjectNodeListRequest)
	}
	c.sideOpts = []coreharness.CoreOption{coreharness.RoutesOnly(routes...), coreharness.HooksOnly(coreharness.FeedHooks...)}
	coreSide := coreharness.NewCore(t, c.core.eng, c.sideOpts...)
	c.side = coreSide
	c.bus = harness.NewBus(t, c.edgeSide(), harness.CoreSide{CoreStore: coreDB, CoreIngestor: coreSide.Ingestor})
	harness.StartBinsFeed(t, c.bus, coreSide.Data, edge)
	c.registerEdge()
	if o.nodeList {
		c.askNodeList()
	}
	if o.mirror {
		mustNil(t, edgemessaging.NewPlantClaimsPublisher(edge.DB, "edge.test", 0).PublishChanged(c.processID),
			"publish plant claims")
	}
	c.settle()
	if o.claimC {
		// Another station's line draws C from B's market. Its claim reaches
		// Core's mirror the way every claim does, by process; this cell's
		// publisher owns KSR-PROC only, so the two do not overwrite each other.
		mustNil(t, coreDB.ReplacePlantClaims("KSR-PROC-C",
			[]coreplantclaims.StyleRow{{ProcessID: "KSR-PROC-C", StyleID: "KSR-STY-C", ConfigGen: 1, IsActive: true}},
			[]coreplantclaims.ClaimRow{{ProcessID: "KSR-PROC-C", StyleID: "KSR-STY-C", CoreNodeName: "KSR-LINE-C",
				Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSimple, PayloadCode: ksrPartC,
				InboundSource: ksrMktB}}, 0), "a claim that sources C from B's market")
	}
	if o.buriedB {
		for _, part := range []string{ksrPartA, ksrPartB, ksrPartC} {
			srcs, err := coreDB.ReturnSourcesForPayload(part, nil)
			mustNil(t, err, "return sources for "+part)
			t.Logf("case e: Core's claim mirror sources %s from %v", part, srcs)
		}
		srcs, err := coreDB.ReturnSourcesForPayload(ksrPartA, nil)
		mustNil(t, err, "return sources for "+ksrPartA)
		if len(srcs) == 0 && o.role == protocol.ClaimRoleConsume {
			t.Fatalf("Core's claim mirror names no source for %s after the publish", ksrPartA)
		}
	}
	return c
}

// unbreached and breached are the line's remaining count away from and at the
// claim's level (reorder point 10 for consume; capacity 40 for produce).
func (c *ksrCell) unbreached() int {
	if c.role == protocol.ClaimRoleProduce {
		return 5
	}
	return 30
}

func (c *ksrCell) breached() int {
	if c.role == protocol.ClaimRoleProduce {
		return 40
	}
	return 5
}

// settle pumps the bus (pump) until both outboxes stay empty.
//
// The quiet window is what lets a message that a goroutine is still writing
// land before settle calls the bus empty, and an absence read straight after
// a settle is only as good as it. Each settle pays it once: a recovery cell
// settles about seventy times (69 in consume/two_robot/a), so at 10ms the
// windows are under a second of a cell's several; the rest of a settle is the
// pumps and Core's bins pushes after each (harness.BinsFeed). A message the
// window misses is not lost; the next tick pumps it, and the waits on an
// outcome go through eventually.
func (c *ksrCell) settle() {
	for i := 0; i < 40; i++ {
		if c.pump() == 0 {
			// Core runs a press of the station's log on a goroutine of its own.
			select {
			case <-c.side.Acts.Idle():
			case <-time.After(30 * time.Second):
				c.t.Fatal("Core has run one press of the station's log for 30 s")
			}
			time.Sleep(10 * time.Millisecond)
			if c.pump() == 0 {
				return
			}
		}
	}
}

// edgeSide is the cell's station as a bus takes it.
func (c *ksrCell) edgeSide() harness.EdgeSide {
	side := harness.EdgeSide{EdgeStore: c.edge.DB, EdgeIngestor: c.edge.Ingestor}
	if c.ship != nil {
		side.Ship = c.ship.ShipPending
	}
	return side
}

// pump is one pass of a counted cell's log shipper (ship), as a row written
// rings it in a plant, then the bus pumped: the pages ride the Edge's outbox.
// It returns the messages the bus delivered.
func (c *ksrCell) pump() int {
	if c.ship != nil {
		mustNil(c.t, c.ship.ShipPending(), "ship the station log")
	}
	return c.bus.PumpAll()
}

// tick is the world moving with no person in it: messages flow and Core's
// fulfillment scanner passes once.
func (c *ksrCell) tick() {
	c.settle()
	c.core.eng.RunFulfillmentScan()
	c.settle()
}

// ksrPasses is the waits' budget in the cell's own passes (ticks): five times
// the most any of the package's waits has needed (11, a changeover).
const ksrPasses = 60

// eventually waits until ok, a read of the world that changes nothing, holds:
// it settles the bus and checks before its first tick (the conditions read
// Core's row for an order the Edge has just made, which a check before any
// pump fails to find), then ticks until ok holds. It gives up only when both
// budgets are spent, as the cell waits on two kinds of thing:
//
//   - What the cell moves itself: each pass pumps the bus and runs the scan, so
//     a changeover takes the same passes however slow the host (11 alone and 11
//     beside a fanned-out gate, while a pass slowed from ~0.1 s to 1.7 s and a
//     15 s deadline failed). So: at least ksrPasses passes.
//   - What runs on a real timer: Core's 2 s robot poll. There a fast host needs
//     more passes, and a count alone would fail it. So: at least 15 s.
func (c *ksrCell) eventually(what string, ok func() bool) {
	c.t.Helper()
	c.wait(what, false, ok)
}

// driveUntil is eventually for an ok that moves the world itself (it steps
// the fleet, drives an order or confirms a delivery): it ticks BEFORE each
// check, so the drive always follows a pump and a scan. Checking first would
// move the first drive ahead of them and change the order the cell's orders
// move in.
func (c *ksrCell) driveUntil(what string, ok func() bool) {
	c.t.Helper()
	c.wait(what, true, ok)
}

// wait is eventually and driveUntil: tickFirst is driveUntil's order. Its pass
// count is ticks, so a check that held after the first settle is 0 passes.
func (c *ksrCell) wait(what string, tickFirst bool, ok func() bool) {
	c.t.Helper()
	start := time.Now()
	pass := 0
	if !tickFirst {
		c.settle()
		if ok() {
			return
		}
	}
	for {
		pass++
		c.tick()
		if ok() {
			return
		}
		if pass >= ksrPasses && time.Since(start) >= 15*time.Second {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.dump("timed out: " + what)
	c.t.Fatalf("timed out waiting for: %s (%d passes, %s)", what, pass, time.Since(start).Round(time.Millisecond))
}

func (c *ksrCell) coreOf(o domain.Order) *coreorders.Order {
	c.t.Helper()
	co, err := c.core.eng.DB().GetOrderByUUID(o.UUID)
	mustNil(c.t, err, "core order for "+o.UUID)
	return co
}

func (c *ksrCell) edgeRow(id int64) *domain.Order {
	c.t.Helper()
	e, err := c.edge.DB.GetOrder(id)
	mustNil(c.t, err, "edge order")
	return e
}

// rows is every Edge order of the process, newest last.
func (c *ksrCell) rows() []domain.Order {
	c.t.Helper()
	all, err := c.edge.DB.ListOrdersByProcess(c.processID)
	mustNil(c.t, err, "edge rows")
	return all
}

func (c *ksrCell) live() []domain.Order {
	var out []domain.Order
	for _, o := range c.rows() {
		if !protocol.IsTerminal(o.Status) {
			out = append(out, o)
		}
	}
	return out
}

func (c *ksrCell) newRows(after int64) []domain.Order {
	var out []domain.Order
	for _, o := range c.rows() {
		if o.ID > after {
			out = append(out, o)
		}
	}
	return out
}

func (c *ksrCell) lastID() int64 {
	var top int64
	for _, o := range c.rows() {
		top = max(top, o.ID)
	}
	return top
}

// dump logs what the station and Core show for every order of the process.
func (c *ksrCell) dump(label string) {
	c.t.Helper()
	c.t.Logf("── %s ──", label)
	for _, o := range c.rows() {
		co, err := c.core.eng.DB().GetOrderByUUID(o.UUID)
		core := "no Core row"
		if err == nil {
			bin := int64(0)
			if coreCart(co) != nil {
				bin = *coreCart(co)
			}
			core = fmt.Sprintf("status=%s cause=%q reason=%q vendor=%q bin=%d", co.Status, co.QueueCause,
				co.QueueReason, co.VendorOrderID, bin)
		}
		c.t.Logf("  edge %d %s %s->%s %s | Edge: status=%s reason=%q code=%q | Core: %s",
			o.ID, o.OrderType, o.SourceNode, o.DeliveryNode, o.PayloadCode, o.Status, o.QueueReason, o.QueueCode, core)
		if err == nil {
			res, rerr := c.core.eng.DB().ListReservationsByOrder(co.ID)
			if rerr != nil {
				c.t.Logf("    Core order %d: reservations unreadable: %v", co.ID, rerr)
			}
			for _, r := range res {
				c.t.Logf("    Core order %d holds a %v reservation (%v) on bin %d / node %s", co.ID, r.Kind, r.State,
					r.BinID, c.nodeName(&r.NodeID))
			}
		}
	}
	bins, berr := c.core.eng.DB().ListBins()
	if berr != nil {
		c.t.Logf("  bins unreadable: %v", berr)
	}
	for _, b := range bins {
		at := "nowhere"
		if b.NodeID != nil {
			if n, err := c.core.eng.DB().GetNode(*b.NodeID); err == nil {
				at = n.Name
			}
		}
		claimed := int64(0)
		if b.ClaimedBy != nil {
			claimed = *b.ClaimedBy
		}
		c.t.Logf("  bin %s at %s payload=%q status=%s claimed=%d", b.Label, at, b.PayloadCode, b.Status, claimed)
	}
}

// ── the fleet ───────────────────────────────────────────────────────────────

// robotFor is the robot on a vendor order: one per order, kept across the
// separate calls that drive it.
func (c *ksrCell) robotFor(vid string) string {
	if r, ok := c.robots[vid]; ok {
		return r
	}
	// A recovery order is pinned to the robot already carrying the bin.
	if c.deck != nil {
		if r := c.deck.pinnedTo(vid); r != "" {
			c.robots[vid] = r
			return r
		}
	}
	c.robot++
	r := fmt.Sprintf("KSR-AMR-%d", c.robot)
	c.robots[vid] = r
	return r
}

// drive moves one Core order's vendor order through states, its robot on it.
func (c *ksrCell) drive(o *coreorders.Order, states ...string) {
	c.t.Helper()
	if o.VendorOrderID == "" {
		c.t.Fatalf("order %d (%s) has no vendor order to drive", o.ID, o.Status)
	}
	robot := c.robotFor(o.VendorOrderID)
	for _, s := range states {
		for i := 0; ; i++ {
			_, _, deferred := c.core.sim.DriveStateWithRobot(o.VendorOrderID, s, robot)
			if !deferred {
				break
			}
			if i > 20 {
				c.t.Fatalf("vendor order %s: %s deferred for good", o.VendorOrderID, s)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	c.settle()
}

// liftAt is the fleet reporting the order's pickup block at node done, as the
// real poller does mid-order: Core frees the slot and puts the bin in transit.
// settle pumps the messages that follows.
func (c *ksrCell) liftAt(o *coreorders.Order, node string, settle bool) bool {
	c.t.Helper()
	v := c.core.sim.GetOrder(o.VendorOrderID)
	if v == nil {
		return false
	}
	for _, b := range v.Blocks {
		if b.Location == node {
			ok := c.core.sim.CompleteBlock(o.VendorOrderID, b.BlockID, b.Location, b.BinTask, 0, 0)
			if settle {
				c.settle()
			}
			return ok
		}
	}
	return false
}

// vendorState is the simulator's state for a vendor order, "" when it has none.
func (c *ksrCell) vendorState(vid string) string {
	if vid == "" {
		return ""
	}
	if v := c.core.sim.GetOrder(vid); v != nil {
		return v.State
	}
	return ""
}

// fleetStep is the fleet carrying every plain order it holds one step on:
// CREATED to RUNNING, RUNNING to FINISHED, or, for a dig leg that dwells at
// the lane until Core gives it somewhere to go, RUNNING to WAITING and, once
// Core has sealed it, on to FINISHED. Swap legs (complex) are not the fleet's
// to finish: they wait for the operator. Returns how many orders moved.
func (c *ksrCell) fleetStep() int {
	moved := 0
	active, err := c.core.eng.DB().ListActiveOrders()
	mustNil(c.t, err, "core active orders")
	for _, o := range active {
		if o.OrderType == protocol.OrderTypeComplex || o.VendorOrderID == "" {
			continue
		}
		view := c.core.sim.GetOrder(o.VendorOrderID)
		if view == nil {
			continue
		}
		switch view.State {
		case "CREATED":
			c.drive(o, "RUNNING")
		case "RUNNING":
			if dispatch.IsGateStaged(o) && !view.Complete {
				c.drive(o, "WAITING")
			} else {
				c.drive(o, "FINISHED")
			}
		case "WAITING":
			if !view.Complete {
				continue
			}
			c.drive(o, "RUNNING", "FINISHED")
		default:
			continue
		}
		moved++
	}
	return moved
}

// quiet lets the world run with nobody touching anything: messages flow,
// Core's scanner passes, the fleet carries what it has, until nothing moves.
// An order of Core's own that has landed and is not confirmed yet is still
// moving: the engine confirms those on a goroutine (engine/window_pulls.go).
func (c *ksrCell) quiet() {
	c.t.Helper()
	still := 0
	for i := 0; i < 80 && still < 2; i++ {
		c.tick()
		if c.fleetStep() == 0 && !c.ownUnconfirmed() {
			still++
		} else {
			still = 0
		}
	}
}

// ownUnconfirmed reports an order Core made for the spot (KeepSpare), or for a
// tap at a loader's window (TapWindow), that has set its bin down and is
// not confirmed.
func (c *ksrCell) ownUnconfirmed() bool {
	c.t.Helper()
	active, err := c.core.eng.DB().ListActiveOrders()
	mustNil(c.t, err, "core active orders")
	return slices.ContainsFunc(active, func(o *coreorders.Order) bool {
		return o.Status == protocol.StatusDelivered && (strings.HasPrefix(o.EdgeUUID, dispatch.SpareEdgeUUIDPrefix) ||
			strings.HasPrefix(o.EdgeUUID, dispatch.SendOutEdgeUUIDPrefix))
	})
}

// ── what stands where ───────────────────────────────────────────────────────

func (c *ksrCell) nodeName(id *int64) string {
	if id == nil {
		return ""
	}
	n, err := c.core.eng.DB().GetNode(*id)
	if err != nil {
		return ""
	}
	return n.Name
}

// spareOnSpot is the A spare standing on the spot, or nil: a bin of A's
// carrier, full of A on a consume cell, empty on a produce cell.
func (c *ksrCell) spareOnSpot() *corebins.Bin {
	bins, err := c.core.eng.DB().ListBins()
	mustNil(c.t, err, "bins")
	for _, b := range bins {
		if c.nodeName(b.NodeID) != ksrSpot || b.BinTypeID != c.typeA.ID {
			continue
		}
		if c.role == protocol.ClaimRoleConsume && b.PayloadCode != ksrPartA {
			continue
		}
		if c.role == protocol.ClaimRoleProduce && b.PayloadCode != "" {
			continue
		}
		return b
	}
	return nil
}

// inB reports whether a node is B's market or under it (a slot, a lane slot).
func (c *ksrCell) inB(id *int64) bool {
	for hops := 0; id != nil && hops < 4; hops++ {
		if *id == c.mktB.ID {
			return true
		}
		n, err := c.core.eng.DB().GetNode(*id)
		if err != nil {
			return false
		}
		id = n.ParentID
	}
	return false
}

// ksrIsRetrieve is either spelling of a retrieve: Core promotes a produce
// refill to retrieve_empty and Edge's row follows.
func ksrIsRetrieve(t protocol.OrderType) bool {
	return t == protocol.OrderTypeRetrieve || t == protocol.OrderTypeRetrieveEmpty
}

// ── the swap ────────────────────────────────────────────────────────────────

func (c *ksrCell) operatorRequest() {
	c.t.Helper()
	var err error
	if c.role == protocol.ClaimRoleProduce {
		_, err = c.edge.Engine.RequestProduceSwap(c.nodeID, 0)
	} else {
		_, err = c.edge.Engine.RequestNodeMaterial(c.nodeID, 1)
	}
	if err != nil {
		c.dump("REQUEST refused")
		c.t.Fatalf("operator REQUEST for A refused: %v", err)
	}
}

// sweep fires the demand reconciler's ticker once: one pass of the production
// level sweep, which runs the keep-staged keeper before the level. It returns
// once the loop has taken the tick (so the pass before it has ended); the pass
// runs on the reconciler's goroutine.
func (c *ksrCell) sweep() {
	c.t.Helper()
	select {
	case c.kick.c <- time.Now():
	case <-time.After(5 * time.Second):
		c.t.Fatal("the demand reconciler did not take the tick")
	}
}

// levelKeeper sets the line's count at its level and fires the demand
// reconciler's ticker once: one pass of the production level sweep. The pass
// runs on the reconciler's goroutine; this waits for the legs it asks for.
func (c *ksrCell) levelKeeper() {
	c.t.Helper()
	mustNil(c.t, c.edge.DB.SetProcessNodeRuntime(c.nodeID, &c.claimA, c.breached()), "count at the level")
	before := c.lastID()
	c.sweep()
	// The produce request's Core reads have taken several seconds on a loaded
	// docker host; give the pass room.
	for i := 0; i < 600; i++ {
		for _, o := range c.newRows(before) {
			if o.OrderType == protocol.OrderTypeComplex {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	c.dump("the level keeper asked for nothing")
	if active, err := c.edge.DB.ListActiveOrdersByProcessNode(c.nodeID); err == nil {
		for _, o := range active {
			c.t.Logf("  the line's active row %d %s %s->%s %s", o.ID, o.OrderType, o.SourceNode, o.DeliveryNode, o.Status)
		}
	}
	ok, why := c.edge.Engine.CanAcceptOrders(c.nodeID)
	rt, rterr := c.edge.DB.GetProcessNodeRuntime(c.nodeID)
	mustNil(c.t, rterr, "the line's runtime row")
	level, auto := 0, false
	if claims, err := c.edge.DB.ListStyleNodeClaims(c.styleA); err == nil && len(claims) > 0 {
		level, auto = claims[0].DemandLevel(), claims[0].AutoReorder
	}
	c.t.Fatalf("the level keeper, with the count at the level, asked for no swap "+
		"(node accepting=%v: %s; count now %d; claim level %d, auto_reorder %v)", ok, why, rt.RemainingUOPCached, level, auto)
}

// swap runs one swap the trigger asks for to the end (finishSwap). Returns the
// legs and whether they went to the fleet on the first pass (the fast swap).
func (c *ksrCell) swap(label string, trigger func()) (legs []domain.Order, fast bool) {
	c.t.Helper()
	before := c.lastID()
	trigger()
	c.tick()
	for _, o := range c.newRows(before) {
		if o.OrderType == protocol.OrderTypeComplex {
			legs = append(legs, o)
		}
	}
	want := 2
	if c.mode == protocol.SwapModeSingleRobot || c.mode == protocol.SwapModeSequential {
		want = 1
	}
	if len(legs) != want {
		c.dump(label)
		c.t.Fatalf("%s: %d swap legs, want %d", label, len(legs), want)
	}
	fast = true
	for _, l := range legs {
		if c.coreOf(l).VendorOrderID == "" {
			fast = false
		}
	}
	c.finishSwap(label, legs, nil)
	return legs, fast
}

// finishSwap runs a swap whose legs are made to the end: its legs go to the
// fleet, the robots reach their waits, the operator releases, the robots
// finish (the evac first, so the line is clear for the supply), the operator
// confirms. The fleet carries the plain orders it has meanwhile. at, when
// set, is called once the legs are with the fleet and once they have staged,
// to read the world between.
func (c *ksrCell) finishSwap(label string, legs []domain.Order, at func(stage string)) {
	c.t.Helper()
	// Evac (bound away from the line) first.
	if len(legs) == 2 && legs[0].DeliveryNode == ksrLine {
		legs[0], legs[1] = legs[1], legs[0]
	}
	c.driveUntil(label+": the swap's legs with the fleet", func() bool {
		c.fleetStep()
		for _, l := range legs {
			if c.coreOf(l).VendorOrderID == "" {
				return false
			}
		}
		return true
	})
	if at != nil {
		at("with the fleet")
	}
	if c.mode == protocol.SwapModeSequential {
		c.seqCycle(label, legs[0])
		return
	}
	for _, l := range legs {
		c.drive(c.coreOf(l), "RUNNING", "WAITING")
	}
	c.eventually(label+": the legs staged at Edge", func() bool {
		for _, l := range legs {
			if c.edgeRow(l.ID).Status != protocol.StatusStaged {
				return false
			}
		}
		return true
	})
	if at != nil {
		at("staged")
	}
	disp := edgeengine.ReleaseDisposition{CalledBy: "ksr-operator"}
	if c.disp != nil {
		disp = *c.disp
	}
	if c.mode == protocol.SwapModeSingleRobot {
		mustNil(c.t, c.edge.Engine.ReleaseOrderWithLineside(legs[0].ID, disp), label+": release")
	} else {
		mustNil(c.t, c.edge.Engine.ReleaseStagedOrders(c.nodeID, disp), label+": release")
	}
	c.settle()
	for _, l := range legs {
		c.drive(c.coreOf(l), "RUNNING", "FINISHED")
	}
	c.driveUntil(label+": the legs delivered and confirmed", func() bool {
		done := true
		for _, l := range legs {
			if c.edgeRow(l.ID).Status == protocol.StatusDelivered {
				mustNil(c.t, c.edge.Engine.OrderManager().ConfirmDelivery(l.ID, 1), "confirm")
			}
			if !protocol.IsTerminal(c.edgeRow(l.ID).Status) || !protocol.IsTerminal(c.coreOf(l).Status) {
				done = false
			}
		}
		return done
	})
	for _, l := range legs {
		if s := c.coreOf(l).Status; s != protocol.StatusConfirmed {
			c.t.Errorf("%s: leg %d ended %s at Core, want confirmed", label, l.ID, s)
		}
	}
}

// seqCycle runs a sequential line's swap to the end: the removal waits at the
// line; the operator releases it, which calls the backfill; the removal and
// then the backfill finish, the fleet carrying the plain orders meanwhile (the
// backfill fetches its carrier from the spot, and waits there for one when the
// spot is bare); the operator confirms.
func (c *ksrCell) seqCycle(label string, removal domain.Order) {
	c.t.Helper()
	c.seqAtTheLine(label, removal)
	backfill := c.seqRelease(label, removal)
	c.drive(c.coreOf(removal), "RUNNING", "FINISHED")
	c.driveUntil(label+": the removal and the backfill delivered and confirmed", func() bool {
		c.fleetStep()
		if co := c.coreOf(backfill); co.VendorOrderID != "" {
			switch c.vendorState(co.VendorOrderID) {
			case "CREATED", "RUNNING":
				c.drive(co, "RUNNING", "FINISHED")
			}
		}
		done := true
		for _, o := range []domain.Order{removal, backfill} {
			if c.edgeRow(o.ID).Status == protocol.StatusDelivered {
				mustNil(c.t, c.edge.Engine.OrderManager().ConfirmDelivery(o.ID, 1), "confirm")
			}
			if !protocol.IsTerminal(c.edgeRow(o.ID).Status) || !protocol.IsTerminal(c.coreOf(o).Status) {
				done = false
			}
		}
		return done
	})
	for _, o := range []domain.Order{removal, backfill} {
		if s := c.coreOf(o).Status; s != protocol.StatusConfirmed {
			c.t.Errorf("%s: order %d ended %s at Core, want confirmed", label, o.ID, s)
		}
	}
}

// fill runs what the trigger asks for on a bare line to the end: the whole
// swap, less what Core leaves out because the floor has no bin to take away.
// The line is bare, then one bin of A stands there (the line's own old one
// may have gone home and be the next one fetched), and every order has ended: at
// least one confirmed, and none in any way but confirmed or skipped.
func (c *ksrCell) fill(label string, trigger func()) {
	c.t.Helper()
	before := c.lastID()
	c.lineHolds(label + ", asked")
	trigger()
	c.carryToRest(before)
	c.lineHoldsOne(label, c.typeA, "")
	confirmed := 0
	for _, o := range c.newRows(before) {
		edge, core := c.edgeRow(o.ID).Status, c.coreOf(o).Status
		if edge != core || (core != protocol.StatusConfirmed && core != protocol.StatusSkipped) {
			c.t.Errorf("%s: order %d ended %s at the Edge and %s at Core, want confirmed or skipped at both", label,
				o.ID, edge, core)
		}
		if core == protocol.StatusConfirmed {
			confirmed++
		}
	}
	if confirmed == 0 {
		c.dump(label)
		c.t.Errorf("%s: no order was confirmed", label)
	}
}

// land carries a delivery to the line that waits nowhere, a bare line's supply
// leg, to delivered at both ends: nobody has confirmed it.
func (c *ksrCell) land(label string, o domain.Order) {
	c.t.Helper()
	c.driveUntil(label+" with the fleet", func() bool { return c.coreOf(o).VendorOrderID != "" })
	c.drive(c.coreOf(o), "RUNNING", "FINISHED")
	c.driveUntil(label+" landed", func() bool {
		return c.edgeRow(o.ID).Status == protocol.StatusDelivered && c.coreOf(o).Status == protocol.StatusDelivered
	})
}

// ── the changeover and its moments ──────────────────────────────────────────

// ksrCO is what the changeover start made: its legs and the return of A's
// spare. It makes no refill. B reaches the spot on the orders bringingB names:
// the keeper's refill, or a leg that parks its carrier there.
type ksrCO struct {
	since         int64
	legs, returns []domain.Order
}

func (c *ksrCell) startChangeover() ksrCO {
	c.t.Helper()
	before := c.lastID()
	if _, err := c.edge.Engine.StartProcessChangeover(c.processID, c.styleB, "ksr", ""); err != nil {
		c.t.Fatalf("changeover to B: %v", err)
	}
	c.tick()
	co := ksrCO{since: before}
	refills := 0
	for _, o := range c.newRows(before) {
		switch {
		case o.OrderType == protocol.OrderTypeComplex:
			co.legs = append(co.legs, o)
		case ksrIsRetrieve(o.OrderType) && o.DeliveryNode == ksrSpot:
			refills++
		case o.OrderType == protocol.OrderTypeMove && o.SourceNode == ksrSpot:
			co.returns = append(co.returns, o)
		}
	}
	if len(co.returns) != 1 || refills != 0 {
		c.dump("changeover start")
		c.t.Fatalf("the changeover made returns=%d refills=%d, want A's spare sent back and no refill: "+
			"the keeper refills the spot", len(co.returns), refills)
	}
	return co
}

// bringingB is every order of the line that brings a B carrier to the spot
// since the start: the keeper's refill, where no leg sets a carrier down there,
// or a changeover leg parking its carrier on the spot as its inbound staging.
func (c *ksrCell) bringingB(co ksrCO) []domain.Order {
	c.t.Helper()
	var out []domain.Order
	for _, o := range c.newRows(co.since) {
		switch {
		case ksrIsRetrieve(o.OrderType) && o.DeliveryNode == ksrSpot && o.PayloadCode == ksrPartB:
			out = append(out, o)
		case o.OrderType == protocol.OrderTypeComplex && c.dropsOnSpot(o):
			out = append(out, o)
		}
	}
	return out
}

// legSteps is an Edge order's steps.
func (c *ksrCell) legSteps(o domain.Order) []protocol.ComplexOrderStep {
	c.t.Helper()
	raw, err := c.edge.DB.GetOrderStepsJSON(o.ID)
	mustNil(c.t, err, "steps")
	var steps []protocol.ComplexOrderStep
	if raw != "" {
		mustNil(c.t, json.Unmarshal([]byte(raw), &steps), "decode steps")
	}
	return steps
}

func (c *ksrCell) dropsOnSpot(o domain.Order) bool {
	for _, s := range c.legSteps(o) {
		if s.Action == protocol.ActionDropoff && s.Node == ksrSpot {
			return true
		}
	}
	return false
}

// lastDropAt is where an order's last set-down is: its delivery node for a
// plain order.
func (c *ksrCell) lastDropAt(o domain.Order) string {
	steps := c.legSteps(o)
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Action == protocol.ActionDropoff {
			return steps[i].Node
		}
	}
	return o.DeliveryNode
}

// landOnSpot runs an order bringing B until its carrier stands on the spot: a
// refill or a stage order to its end, a leg that goes on from the spot to its
// set-down there.
func (c *ksrCell) landOnSpot(e domain.Order, o *coreorders.Order) {
	c.t.Helper()
	if c.lastDropAt(e) == ksrSpot {
		c.drive(o, "FINISHED")
		return
	}
	v := c.core.sim.GetOrder(o.VendorOrderID)
	if v == nil {
		c.notReached(fmt.Sprintf("leg %d has no vendor order", e.ID))
	}
	// The fleet reports each block up to the set-down, in order, as the poller
	// does: the fetch's lift, then the set-down on the spot.
	for _, b := range v.Blocks {
		if !c.core.sim.CompleteBlock(o.VendorOrderID, b.BlockID, b.Location, b.BinTask, 0, 0) {
			c.notReached(fmt.Sprintf("leg %d: block %s at %s did not complete", e.ID, b.BinTask, b.Location))
		}
		c.settle()
		if b.Location == ksrSpot && b.BinTask == "JackUnload" {
			return
		}
	}
	c.notReached(fmt.Sprintf("leg %d has no set-down at the spot", e.ID))
}

// swapLegs is the changeover's legs that work the line: every leg but a stage
// order, whose last set-down is the spot (a single-robot changeover parking B
// on the spot as its inbound staging).
func (c *ksrCell) swapLegs(co ksrCO) []domain.Order {
	var out []domain.Order
	for _, l := range co.legs {
		if c.lastDropAt(l) != ksrSpot {
			out = append(out, l)
		}
	}
	return out
}

// notReached stops a case whose moment could not be set up.
func (c *ksrCell) notReached(what string) {
	c.t.Helper()
	c.dump("NOT REACHED")
	c.t.Fatalf("NOT REACHED: %s", what)
}

// spareLeaves runs A's spare's return to its end: the robot lifts it and sets
// it down in A's market. Messages flow; Core's scanner does not pass.
func (c *ksrCell) spareLeaves(co ksrCO) {
	c.t.Helper()
	ret := c.coreOf(co.returns[0])
	if ret.VendorOrderID == "" {
		c.notReached("A's spare's return never went to the fleet")
	}
	c.drive(ret, "RUNNING", "FINISHED")
	if c.spareOnSpot() != nil {
		c.notReached("A's spare is still on the spot after its return finished")
	}
}

// bFlying waits for an order bringing B to the spot to go to the fleet and
// puts a robot on it: from here a cancel cannot withdraw it.
func (c *ksrCell) bFlying(co ksrCO) (domain.Order, *coreorders.Order) {
	c.t.Helper()
	var edgeRow domain.Order
	var flying *coreorders.Order
	c.eventually("an order bringing B to the spot with the fleet", func() bool {
		for _, r := range c.bringingB(co) {
			if o := c.coreOf(r); o.VendorOrderID != "" {
				edgeRow, flying = r, o
				return true
			}
		}
		return false
	})
	c.drive(flying, "RUNNING")
	return edgeRow, flying
}

func (c *ksrCell) bOnSpot() bool {
	bins, err := c.core.eng.DB().ListBins()
	mustNil(c.t, err, "bins")
	for _, b := range bins {
		if c.nodeName(b.NodeID) == ksrSpot && b.BinTypeID == c.typeB.ID {
			return true
		}
	}
	return false
}

type ksrMoment struct {
	name string
	what string
	// at runs the changeover up to the moment of the cancel.
	at func(c *ksrCell, co ksrCO)
	// buriedB stocks B's market as a lane with B's only bin dug for.
	buriedB bool
	// claimC: a claim names the dig's blocker's part (see ksrOpts).
	claimC bool
	// mirror: Core's mirror holds the cell's claims (see ksrOpts), which is
	// where Core reads the home of a bin a cancelled order set down short
	// (dispatch.Dispatcher.BinHome).
	mirror bool
	// singleRobot: the moment exists only in the single-robot changeover leg.
	singleRobot bool
	// staging: the moment exists only in the two staging modes (ksrStaging),
	// where the changeover legs hold at the spot, their inbound staging.
	staging bool
	// swapRobots: the moment exists only where the changeover sends a leg that
	// works the line (swapLegs).
	swapRobots bool
	// lineEmpty: the cancel leaves the line without a bin, so the operator's
	// REQUEST is answered by a plain delivery to the line, not a swap: a full on
	// a consume cell, an empty on a produce cell.
	lineEmpty bool
	// afterCancel runs once the cancel is in, before the cell is left alone.
	afterCancel func(c *ksrCell)
	// leftAlone runs once the cell has been left alone after the cancel,
	// before the operator's REQUEST.
	leftAlone func(c *ksrCell, co ksrCO)
}

var ksrMoments = []ksrMoment{
	{name: "a", what: "before A's spare has left the spot", at: func(c *ksrCell, co ksrCO) {
		if st := c.vendorState(c.coreOf(co.returns[0]).VendorOrderID); st != "" && st != "CREATED" {
			c.notReached("A's spare's return already has a robot: " + st)
		}
		if c.spareOnSpot() == nil {
			c.notReached("A's spare is not on the spot")
		}
	}},
	{name: "b", what: "after A's spare left, before B is dispatched to the spot", at: ksrSpareLifted,
		leftAlone: func(c *ksrCell, co ksrCO) {
			// The two staging modes: the changeover legs hold at the spot, their
			// inbound staging, so they wait for it and the cancel races Core's
			// dispatch of them (cancelPath). Here the race is left to itself.
			if ksrStaging(c.mode) {
				c.cancelPath(co)
			}
		}},
	{name: "b-dispatched", what: "after A's spare left and Core dispatched the changeover's legs, before Edge hears of it",
		staging: true, at: func(c *ksrCell, co ksrCO) {
			ksrSpareLifted(c, co)
			// The race's other side, on purpose: Core's scanner passes before the
			// cancel, as the pass the lift started does when it wins, and hands the
			// legs waiting for the spot to the fleet. Nothing is pumped, so Edge
			// still holds every order bringing B as not yet with the fleet (checked
			// below) and cancels them as it would in moment b.
			c.core.eng.RunFulfillmentScan()
			for _, l := range co.legs {
				if c.coreOf(l).VendorOrderID == "" {
					c.notReached(fmt.Sprintf("Core's scan after the lift left leg %d with no vendor order", l.ID))
				}
			}
			for _, r := range c.bringingB(co) {
				if s := c.edgeRow(r.ID).Status; protocol.ChangeoverStartActionFor(s) != protocol.ChangeoverStartCancel {
					c.notReached(fmt.Sprintf("order %d bringing B reads %s at Edge: Edge heard of the dispatch", r.ID, s))
				}
			}
		}, leftAlone: func(c *ksrCell, co ksrCO) {
			if p := c.cancelPath(co); p != ksrCancelledDispatched {
				c.t.Errorf("the legs Core dispatched before the cancel took the path %q, want %q", p, ksrCancelledDispatched)
			}
		}},
	{name: "c", what: "while B is in flight to the spot", at: func(c *ksrCell, co ksrCO) {
		c.spareLeaves(co)
		_, r := c.bFlying(co)
		c.settle()
		e, err := c.edge.DB.GetOrderByUUID(r.EdgeUUID)
		mustNil(c.t, err, "the flying order at Edge")
		if e == nil || protocol.ChangeoverStartActionFor(e.Status) == protocol.ChangeoverStartCancel {
			c.notReached("the order flying B to the spot still reads cancellable at Edge")
		}
	}},
	{name: "d", what: "after B has landed on the spot", at: func(c *ksrCell, co ksrCO) {
		c.spareLeaves(co)
		c.landOnSpot(c.bFlying(co))
		if !c.bOnSpot() {
			c.notReached("the order bringing B set it down but no B bin is on the spot")
		}
	}},
	{name: "e", what: "while B's fetch is a dig", buriedB: true, claimC: true, at: ksrDigMoment},
	{name: "e-held", what: "while B's fetch is a dig, its blocker's part named by no claim", buriedB: true,
		at: ksrDigMoment},
	{name: "f", what: "with the changeover's swap robots at their waits", swapRobots: true, at: func(c *ksrCell, co ksrCO) {
		c.spareLeaves(co)
		c.landOnSpot(c.bFlying(co))
		legs := c.swapLegs(co)
		if len(legs) == 0 {
			c.notReached("the changeover sent no leg that works the line: no swap robot to wait")
		}
		c.driveUntil("the changeover's legs with the fleet", func() bool {
			c.fleetStep()
			for _, l := range legs {
				if c.coreOf(l).VendorOrderID == "" {
					return false
				}
			}
			return true
		})
		for _, l := range legs {
			c.drive(c.coreOf(l), "RUNNING", "WAITING")
		}
		c.eventually("the changeover's legs staged at Edge", func() bool {
			for _, l := range legs {
				if c.edgeRow(l.ID).Status != protocol.StatusStaged {
					return false
				}
			}
			return true
		})
	}, afterCancel: ksrSentHomeArrive},
	{name: "g", what: "with the line's bin parked on outbound staging", singleRobot: true, lineEmpty: true, mirror: true,
		at: ksrParkedMoment},
	{name: "h", what: "before A's spare has left the spot, then the line's bin taken off by hand", lineEmpty: true,
		at: func(c *ksrCell, co ksrCO) {
			if c.spareOnSpot() == nil {
				c.notReached("A's spare is not on the spot")
			}
		},
		afterCancel: func(c *ksrCell) { c.takeLineBinOff() }},
}

// ksrSpareLifted is moments b and b-dispatched up to their cancel. The spot
// freeing kicks Core's fulfillment scanner on its own goroutine, which
// dispatches what waits for the spot, with no pause between to cancel in. So
// the moment is taken as the station sees it: the robot lifts the spare and
// the cancel follows at once, before any message from Core reaches the Edge,
// while the Edge holds every order bringing B as not yet with the fleet. Where
// no leg parks on the spot there should be no such order: no pump has run
// since the lift, so no snapshot has told the keeper of it (Core's push for
// the lift waits for the end of a pump, harness.BinsFeed).
func ksrSpareLifted(c *ksrCell, co ksrCO) {
	ret := c.coreOf(co.returns[0])
	if ret.VendorOrderID == "" {
		c.notReached("A's spare's return never went to the fleet")
	}
	c.drive(ret, "RUNNING")
	if !c.liftAt(ret, ksrSpot, false) || c.spareOnSpot() != nil {
		c.notReached("the return's robot lifted A's spare but Core still has it on the spot")
	}
	for _, r := range c.bringingB(co) {
		if s := c.edgeRow(r.ID).Status; protocol.ChangeoverStartActionFor(s) != protocol.ChangeoverStartCancel {
			c.notReached(fmt.Sprintf("order %d bringing B reads %s at Edge: already with the fleet", r.ID, s))
		}
		if o := c.coreOf(r); o.VendorOrderID != "" {
			c.t.Logf("moment b: Core's scanner had already handed order %d bringing B to the fleet (%s, no robot yet)",
				r.ID, c.vendorState(o.VendorOrderID))
		}
	}
}

// ksrStaging is the two staging modes, where the changeover legs hold at the
// spot (every mode's inbound staging, but sequential and the press have no
// staging hop) and a moment-b cancel races Core's dispatch of them.
func ksrStaging(m protocol.SwapMode) bool {
	return m == protocol.SwapModeTwoRobot || m == protocol.SwapModeSingleRobot
}

// The two paths a moment-b cancel takes at Core in the two staging modes. The
// lift frees the spot, and the bin's update starts a fulfillment scan on a
// goroutine of Core's own (triggerFulfillment, shingo-core/engine/wiring.go)
// that dispatches the legs waiting for the spot; the cancel reaches Core at the
// cell's next pump. Either may come first and both are legal: the legs are
// cancelled while still queued, or the cancel stops their vendor order at the
// fleet. Moment b leaves the race to itself, and it nearly always goes the
// first way (queued in 15 or 16 of 16 runs per cell); nothing short of Core's
// code holds the scan back, so moment b-dispatched forces the second: a scan
// run before the cancel hands the legs to the fleet first.
const (
	ksrCancelledQueued     = "cancelled while queued at Core"
	ksrCancelledDispatched = "cancelled after Core dispatched it"
)

// cancelPath names the path the cancel took at Core for the changeover's legs,
// once the cell has been left alone after it, and asserts that path's own end
// state: each leg cancelled at Core and at Edge, and either no vendor order
// (queued) or its vendor order stopped at the fleet (dispatched). The legs
// should take one path together: Core holds a two-robot changeover's legs to go
// to the fleet together (its queue reason: "the two legs go together"), and a
// pair that went two ways fails here. It returns the path.
func (c *ksrCell) cancelPath(co ksrCO) string {
	c.t.Helper()
	if len(co.legs) == 0 {
		c.notReached("the changeover made no legs for the cancel to race")
	}
	path := ""
	for _, l := range co.legs {
		o := c.coreOf(l)
		p := ksrCancelledQueued
		if o.VendorOrderID != "" {
			p = ksrCancelledDispatched
		}
		switch {
		case path == "":
			path = p
		case p != path:
			c.t.Errorf("the changeover's legs took two paths at the cancel: leg %d %s, another %s", l.ID, p, path)
		}
		if o.Status != protocol.StatusCancelled {
			c.t.Errorf("%s: leg %d reads %s at Core, want cancelled", p, l.ID, o.Status)
		}
		if e := c.edgeRow(l.ID); e.Status != protocol.StatusCancelled {
			c.t.Errorf("%s: leg %d reads %s at Edge, want cancelled", p, l.ID, e.Status)
		}
		if st := c.vendorState(o.VendorOrderID); p == ksrCancelledDispatched && st != "STOPPED" {
			c.t.Errorf("%s: leg %d's vendor order reads %q at the fleet, want STOPPED", p, l.ID, st)
		}
	}
	c.t.Logf("moment b: the changeover's %d leg(s) %s", len(co.legs), path)
	return path
}

// takeLineBinOff is a person lifting the line's bin off by hand and setting it
// down in the outbound destination: Core then reports the line bare.
//
// A store write, not Core's hand move (moveByHand): case h lifts the bin
// while an order is dispatched on it, which the hand move refuses ("bin is
// committed to order 1", BinService's orphaned-order guard, as Move's). So
// Core is told of this move by no door, and the bins go to the Edge as a
// fixture write's do (Bus.PushBins).
func (c *ksrCell) takeLineBinOff() {
	c.t.Helper()
	coreDB := c.core.eng.DB()
	bins, err := coreDB.ListBins()
	mustNil(c.t, err, "bins")
	slot, err := coreDB.GetNodeByName(ksrDest + "-1")
	mustNil(c.t, err, "a slot of the outbound destination")
	for _, b := range bins {
		if c.nodeName(b.NodeID) == ksrLine {
			mustNil(c.t, coreDB.MoveBinClearingStaging(b.ID, slot.ID, true), "take "+b.Label+" off the line")
		}
	}
	c.bus.PushBins()
}

// moveByHand is a person moving a bin on Core's bins page, as www binMove
// moves it: BinService.MoveByHand (the move, with the landing at the new node
// and the Released at the old in its transaction), then the bus's
// EventBinUpdated (moved), which the engine's subscribers and the bins feed
// hear. The page's audit row and stranded-note reset are left out.
func (c *ksrCell) moveByHand(b *corebins.Bin, to int64, what string) {
	c.t.Helper()
	eng := c.core.eng
	_, err := eng.BinService().MoveByHand(b, to)
	mustNil(c.t, err, what)
	var from int64
	if b.NodeID != nil {
		from = *b.NodeID
	}
	eng.EventBus().Emit(coreengine.Event{Type: coreengine.EventBinUpdated, Payload: coreengine.BinUpdatedEvent{
		BinID: b.ID, NodeID: to, Action: coreengine.BinActionMoved, PayloadCode: b.PayloadCode,
		FromNodeID: from, ToNodeID: to,
	}})
}

// ksrParkedMoment runs the single-robot changeover leg past its park: the
// operator releases it, the robot lifts the line's bin and sets it down on
// outbound staging, and the cancel comes before it collects the B spare.
func ksrParkedMoment(c *ksrCell, co ksrCO) {
	c.spareLeaves(co)
	c.landOnSpot(c.bFlying(co))
	swaps := c.swapLegs(co)
	if len(swaps) != 1 {
		c.notReached(fmt.Sprintf("the single-robot changeover made %d swap legs, want 1", len(swaps)))
	}
	leg := swaps[0]
	c.driveUntil("the changeover's leg with the fleet", func() bool {
		c.fleetStep()
		return c.coreOf(leg).VendorOrderID != ""
	})
	c.drive(c.coreOf(leg), "RUNNING", "WAITING")
	c.eventually("the changeover's leg staged at Edge", func() bool {
		return c.edgeRow(leg.ID).Status == protocol.StatusStaged
	})
	mustNil(c.t, c.edge.Engine.ReleaseOrderWithLineside(leg.ID, edgeengine.ReleaseDisposition{CalledBy: "ksr-operator"}),
		"release the changeover's leg")
	c.settle()
	o := c.coreOf(leg)
	c.drive(o, "RUNNING")
	if !c.blockDone(o, ksrLine, "JackLoad") || !c.blockDone(o, ksrOutStg, "JackUnload") {
		c.notReached("the changeover's leg has no lift at the line or set-down on outbound staging")
	}
	bins, err := c.core.eng.DB().ListBins()
	mustNil(c.t, err, "bins")
	for _, b := range bins {
		if b.Label == "KSR-LINE-BIN" && c.nodeName(b.NodeID) == ksrOutStg {
			return
		}
	}
	c.notReached("the line's bin is not on outbound staging after the leg set it down")
}

// blockDone is the fleet reporting the order's first block at node with the
// given task done, as the real poller does mid-order.
func (c *ksrCell) blockDone(o *coreorders.Order, node, task string) bool {
	c.t.Helper()
	v := c.core.sim.GetOrder(o.VendorOrderID)
	if v == nil {
		return false
	}
	for _, b := range v.Blocks {
		if b.Location == node && b.BinTask == task {
			ok := c.core.sim.CompleteBlock(o.VendorOrderID, b.BlockID, b.Location, b.BinTask, 0, 0)
			c.settle()
			return ok
		}
	}
	return false
}

// ksrDigMoment runs the changeover until B's fetch to the spot is a dig whose
// first leg has lifted the blocker and waits at the lane with it. The keeper's
// refill is a plain retrieve, and its dig holds B's lane.
func ksrDigMoment(c *ksrCell, co ksrCO) { ksrDigMomentOf(c, co, true) }

// ksrDigMomentOf is ksrDigMoment; laneHeld says whether the dig must hold B's
// lane, which only a plain retrieve's dig is asked to. A changeover leg digging
// for itself is logged instead.
func ksrDigMomentOf(c *ksrCell, co ksrCO, laneHeld bool) {
	c.spareLeaves(co)
	var child *coreorders.Order
	c.eventually("B's fetch digging, its first leg with the fleet", func() bool {
		for _, r := range c.bringingB(co) {
			parent := c.coreOf(r)
			kids, err := c.core.eng.DB().ListChildOrders(parent.ID)
			mustNil(c.t, err, "children")
			for _, k := range kids {
				if k.VendorOrderID != "" && !protocol.IsTerminal(k.Status) {
					child = k
					return true
				}
			}
		}
		return false
	})
	// The dig's first leg lifts the blocker and dwells at the lane with it,
	// waiting for Core to give it somewhere to go.
	c.drive(child, "RUNNING")
	if !c.liftAt(child, child.SourceNode, true) {
		c.notReached("the dig's first leg has no pickup at " + child.SourceNode)
	}
	// The deck reads loaded from the lift on.
	robot := c.robotFor(child.VendorOrderID)
	c.deck.set(robot, true, true)
	c.eventually("Core's robot poll reads the dig robot's deck loaded", func() bool {
		r, ok := c.core.eng.GetCachedRobotStatus(robot)
		return ok && r.JackState == 1
	})
	c.drive(child, "WAITING")
	held := c.core.eng.Dispatcher().LaneLock().IsLocked(c.laneB.ID)
	c.t.Logf("dig moment: B's lane held=%v", held)
	if laneHeld && !held {
		c.notReached("B's lane is not held by the dig")
	}
	child = c.mustOrder(child.ID)
	if child.ParentOrderID == nil {
		c.notReached("the dig's leg has no parent")
	}
	kids, err := c.core.eng.DB().ListChildOrders(*child.ParentOrderID)
	mustNil(c.t, err, "children at the cancel")
	c.dig = ksrDig{child: child, robot: robot, parentID: *child.ParentOrderID, kids: kids}
	bins, err := c.core.eng.DB().ListBins()
	mustNil(c.t, err, "bins")
	for _, b := range bins {
		if b.Label == "KSR-C-BLOCKER" {
			if coreCart(child) != nil && *coreCart(child) != b.ID {
				c.t.Logf("case e: the dig leg carries bin %d, not the blocker %d", *coreCart(child), b.ID)
			}
			c.dig.blocker = b.ID
			c.t.Logf("case e: at the cancel the blocker %s (payload %q, type %s) is at %s; dig leg %d (%s, %s->%s) on %s, parent %d, %d children",
				b.Label, b.PayloadCode, b.BinTypeCode, c.nodeName(b.NodeID), child.ID, child.Status,
				child.SourceNode, child.DeliveryNode, robot, c.dig.parentID, len(kids))
		}
	}
}

// ksrSentHomeArrive runs to the end each robot the cancel's act at Core sent
// home from its wait and not yet home (sentHomeStep).
func ksrSentHomeArrive(c *ksrCell) {
	c.t.Helper()
	c.quiet()
	c.sentHomeStep()
}

// sentHomeStep runs to the end each robot the cancel's act at Core sent home
// from its wait (dispatch.RedirectedHome) and the fleet has not finished: its
// new rest is appended to the job it waits in, which the fleet then runs, as
// the robot would. Returns how many it ran.
func (c *ksrCell) sentHomeStep() int {
	c.t.Helper()
	ran := 0
	active, err := c.core.eng.DB().ListActiveOrders()
	mustNil(c.t, err, "core active orders")
	for _, o := range active {
		if o.OrderType == protocol.OrderTypeComplex && o.VendorOrderID != "" && dispatch.RedirectedHome(o) &&
			c.vendorState(o.VendorOrderID) != "FINISHED" {
			c.drive(o, "RUNNING", "FINISHED")
			ran++
		}
	}
	return ran
}

// ── the end state ───────────────────────────────────────────────────────────

func (c *ksrCell) assertRecovered() {
	c.t.Helper()
	coreDB := c.core.eng.DB()

	// One A spare on the spot or coming.
	spares := 0
	if c.spareOnSpot() != nil {
		spares++
	}
	for _, o := range c.live() {
		if ksrIsRetrieve(o.OrderType) && o.DeliveryNode == ksrSpot && o.PayloadCode == ksrPartA {
			spares++
		}
	}
	if spares != 1 {
		c.t.Errorf("A spares on the spot or coming = %d, want 1", spares)
	}

	// No non-terminal order for B at this cell, at Edge or at Core.
	for _, o := range c.live() {
		if o.PayloadCode == ksrPartB {
			c.t.Errorf("Edge order %d (%s %s->%s) for B is still %s", o.ID, o.OrderType, o.SourceNode, o.DeliveryNode, o.Status)
		}
	}
	active, err := coreDB.ListActiveOrders()
	mustNil(c.t, err, "core active")
	for _, o := range active {
		// A return of B that set its bin down is done (the delivered-order
		// auto-confirm, below).
		if o.PayloadCode == ksrPartB && !(o.RecoversOrderID != nil && o.Status == protocol.StatusDelivered) {
			c.t.Errorf("Core order %d (%s %s->%s) for B is still %s (cause %q: %s)", o.ID, o.OrderType,
				o.SourceNode, o.DeliveryNode, o.Status, o.QueueCause, o.QueueReason)
		}
	}

	// Nothing left waiting: no live order either side, no swap in the
	// line's slots, no bin claimed.
	for _, o := range c.live() {
		c.t.Errorf("Edge order %d (%s %s->%s %s) left %s: %q", o.ID, o.OrderType, o.SourceNode, o.DeliveryNode,
			o.PayloadCode, o.Status, o.QueueReason)
	}
	for _, o := range active {
		// A carried bin's return that has set its bin down is done. No station
		// receipts it, so it waits for the delivered-order auto-confirm
		// (staging.auto_confirm_delivered, 5 minutes by default), holding nothing.
		if o.RecoversOrderID != nil && o.Status == protocol.StatusDelivered {
			continue
		}
		if o.PayloadCode != ksrPartB {
			c.t.Errorf("Core order %d (%s %s->%s %s) left %s (cause %q: %s)", o.ID, o.OrderType, o.SourceNode,
				o.DeliveryNode, o.PayloadCode, o.Status, o.QueueCause, o.QueueReason)
		}
	}
	rt, err := c.edge.DB.GetProcessNodeRuntime(c.nodeID)
	mustNil(c.t, err, "runtime")
	// A slot may keep pointing at the last swap's finished leg; only a live
	// order there is a swap still in flight.
	for _, slot := range []*int64{rt.ActiveOrderID, rt.StagedOrderID} {
		if slot != nil {
			if o := c.edgeRow(*slot); !protocol.IsTerminal(o.Status) {
				c.t.Errorf("the line's runtime slot holds live order %d (%s, %s)", o.ID, o.OrderType, o.Status)
			}
		}
	}
	bins, err := coreDB.ListBins()
	mustNil(c.t, err, "bins")
	for _, b := range bins {
		if b.ClaimedBy != nil {
			c.t.Errorf("bin %s at %s still claimed by order %d", b.Label, c.nodeName(b.NodeID), *b.ClaimedBy)
		}
	}

	// No lane held, and no reservation (bin, slot, mouth) left with an order
	// that has ended.
	if c.laneB != nil && c.core.eng.Dispatcher().LaneLock().IsLocked(c.laneB.ID) {
		c.t.Errorf("B's lane is still held")
	}
	for _, o := range c.rows() {
		co, err := coreDB.GetOrderByUUID(o.UUID)
		if err != nil || !protocol.IsTerminal(co.Status) {
			continue
		}
		res, err := coreDB.ListReservationsByOrder(co.ID)
		mustNil(c.t, err, "reservations")
		for _, r := range res {
			c.t.Errorf("%s Core order %d (%s) still holds a %v reservation (%v) on bin %d / node %q",
				co.Status, co.ID, co.OrderType, r.Kind, r.State, r.BinID, c.nodeName(&r.NodeID))
		}
	}

	// Every B bin back in B's source, and B's source holding nothing of A's.
	for _, b := range bins {
		if c.heldBlocker && b.ID == c.dig.blocker {
			continue // stored by its own leg (caseEStore)
		}
		if b.BinTypeID == c.typeB.ID && !c.inB(b.NodeID) {
			c.t.Errorf("B bin %s is at %s, not back in %s", b.Label, c.nodeName(b.NodeID), ksrMktB)
		}
		if b.BinTypeID == c.typeA.ID && c.inB(b.NodeID) {
			c.t.Errorf("A bin %s (payload %q) was sent to B's source: it is at %s", b.Label, b.PayloadCode,
				c.nodeName(b.NodeID))
		}
	}
}

// ── the table ───────────────────────────────────────────────────────────────

// ksrDigOnTheSpotsRefill reports whether a buried B is dug by the keeper's
// refill of the spot, the dig moment e cancels at. Only the produce press cell
// has it. In the two staging modes B reaches the spot on the changeover's own
// leg (the start orders no refill), and a leg's fetch is no refill's dig: a
// produce leg's Empty pickup does not dig, and a consume leg digs through its
// own intake. A consume press changing carrier type sends each position its
// own leg from B's market, dug ahead of the spot's refill. The one-position
// sequential cell's leg fetches from the spot, and with no right spare there
// Core sources B for the leg itself, so the spot's refill waits behind it.
func ksrDigOnTheSpotsRefill(role protocol.ClaimRole, mode protocol.SwapMode) bool {
	switch mode {
	case protocol.SwapModeTwoRobot, protocol.SwapModeSingleRobot, protocol.SwapModeSequential:
		return false
	case protocol.SwapModeTwoRobotPressIndex:
		return role == protocol.ClaimRoleProduce
	}
	return true
}

// TestScenario_KeepStagedRecovery_AfterCancelledChangeover cancels a
// changeover from A to B at each moment of the keep-staged spot's handover
// (ksrMoments) and then leaves the cell alone; it must come back by itself, to
// the end state the file's header names. Each subtest builds its own Core,
// Edge, databases and reconciler clock (kickClock), so they run in parallel,
// sharing only the Postgres server.
// cost: 56 leaves, a cell and a moment each, each its own Core, Edge and databases driven through a
// changeover, its cancel and two A cycles, some of its waits on Core's 2 s robot poll (ksrCell.eventually).
// The recovery is choreography across Core and Edge, which neither module's own tests can drive.
func TestScenario_KeepStagedRecovery_AfterCancelledChangeover(t *testing.T) {
	t.Parallel()
	type cell struct {
		role protocol.ClaimRole
		mode protocol.SwapMode
	}
	cells := []cell{
		{protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot},
		{protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot},
		{protocol.ClaimRoleConsume, protocol.SwapModeSingleRobot},
		{protocol.ClaimRoleProduce, protocol.SwapModeSingleRobot},
		// The two modes with no staging hop keep a spare as well: the
		// sequential backfill and the press's refill leg fetch from the spot.
		{protocol.ClaimRoleConsume, protocol.SwapModeSequential},
		{protocol.ClaimRoleProduce, protocol.SwapModeSequential},
		{protocol.ClaimRoleConsume, protocol.SwapModeTwoRobotPressIndex},
		{protocol.ClaimRoleProduce, protocol.SwapModeTwoRobotPressIndex},
	}
	for _, cl := range cells {
		for _, m := range ksrMoments {
			if m.singleRobot && cl.mode != protocol.SwapModeSingleRobot {
				continue
			}
			if m.staging && !ksrStaging(cl.mode) {
				continue // no staging hop in this mode, so no dispatch for the cancel to race
			}
			if m.buriedB && !ksrDigOnTheSpotsRefill(cl.role, cl.mode) {
				continue // the moment does not exist in this cell: see ksrDigOnTheSpotsRefill
			}
			t.Run(fmt.Sprintf("%s/%s/%s", cl.role, cl.mode, m.name), func(t *testing.T) {
				t.Parallel()
				started := time.Now()
				defer func() { t.Logf("case %s ran %s", m.name, time.Since(started).Round(time.Second)) }()
				c := newKsrCell(t, ksrOpts{role: cl.role, mode: cl.mode, buriedB: m.buriedB, claimC: m.claimC, mirror: m.mirror})
				// The cell's rows are logged when the leaf fails, and only then: a
				// passing leaf's log is dropped (go test without -v), so a dump on
				// the green path is reads nobody sees. reached names the last
				// checkpoint the leaf passed.
				reached := "the changeover start"
				t.Cleanup(func() {
					if t.Failed() {
						c.dump("the leaf failed after: " + reached)
					}
				})
				co := c.startChangeover()
				m.at(c, co)
				reached = "at the cancel: " + m.what
				mustNil(t, c.cancel(), "cancel")
				if m.buriedB {
					c.caseEStore()
				}
				if m.afterCancel != nil {
					m.afterCancel(c)
				}

				// Nobody touches anything.
				c.quiet()
				reached = "the cell left alone after the cancel"
				if m.leftAlone != nil {
					m.leftAlone(c, co)
				}

				// 1. The operator asks for A: a normal swap, to the end; on a line
				// the cancel left empty, the swap less its take-away.
				if m.lineEmpty {
					c.fill("REQUEST", c.operatorRequest)
				} else {
					c.swap("REQUEST", c.operatorRequest)
				}
				c.quiet()
				// 2. The level keeper asks for A: the fast swap from a standing spare.
				spare := c.spareOnSpot()
				if spare == nil {
					c.dump("before the level keeper's swap")
					t.Fatalf("no A spare standing on the spot after the first A cycle")
				}
				_, fast := c.swap("level keeper", c.levelKeeper)
				if !fast {
					t.Errorf("the level keeper's swap did not go to the fleet at once: not the fast swap")
				}
				// Where the swap's fetch sets its carrier down: the line, or on a
				// press the deck behind it, the index unchanged.
				wantAt := ksrLine
				if cl.mode == protocol.SwapModeTwoRobotPressIndex {
					wantAt = ksrDeck
				}
				if b, err := c.core.eng.DB().GetBin(spare.ID); err != nil || c.nodeName(b.NodeID) != wantAt {
					t.Errorf("the spare %s that stood on the spot is not at %s after the fast swap", spare.Label, wantAt)
				}
				c.quiet()
				reached = "the end"
				// 3. The end state.
				c.assertRecovered()
				if m.buriedB {
					c.assertNothingCarried("the end")
					c.assertNoTerminalReservations("the end")
				}
			})
		}
	}
}

// ── case e on the join: the carried blocker's return ────────────────────────

func (c *ksrCell) mustOrder(id int64) *coreorders.Order {
	c.t.Helper()
	o, err := c.core.eng.DB().GetOrder(id)
	mustNil(c.t, err, fmt.Sprintf("core order %d", id))
	return o
}

// recoveryRows is every cancel-return / carried-bin recovery_actions row for
// the bin, oldest first.
func (c *ksrCell) recoveryRows(binID int64) []string {
	c.t.Helper()
	rows, err := c.core.eng.DB().DB.Query(`SELECT action, detail, actor FROM recovery_actions
		WHERE target_type = 'bin' AND target_id = $1 ORDER BY id`, binID)
	mustNil(c.t, err, "recovery actions")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a, d, actor string
		mustNil(c.t, rows.Scan(&a, &d, &actor), "scan recovery action")
		out = append(out, a+" | "+actor+" | "+d)
	}
	return out
}

// onDeckOrders is every on-deck (carried-bin) order the bin has had.
func (c *ksrCell) onDeckOrders(binID int64) []*coreorders.Order {
	c.t.Helper()
	ords, err := c.core.eng.DB().ListOrdersByBin(binID, 50)
	mustNil(c.t, err, "orders of the blocker")
	var out []*coreorders.Order
	for _, o := range ords {
		if o.SourceIntent == dispatch.SourceIntentOnDeck {
			out = append(out, o)
		}
	}
	return out
}

// assertNothingCarried: no bin at _TRANSIT or on any robot's carrier node.
func (c *ksrCell) assertNothingCarried(when string) {
	c.t.Helper()
	bins, err := c.core.eng.DB().ListBins()
	mustNil(c.t, err, "bins")
	for _, b := range bins {
		if c.heldBlocker && b.ID == c.dig.blocker {
			continue // stored by its own leg (caseEStore)
		}
		at := c.nodeName(b.NodeID)
		if at == "_TRANSIT" || strings.HasPrefix(at, corebins.CarrierNodePrefix) {
			c.t.Errorf("%s: bin %s (payload %q) is at %s", when, b.Label, b.PayloadCode, at)
		}
	}
}

// assertNoTerminalReservations: no reservation row of any kind (bin, slot,
// mouth, occupancy) owned by a terminal Core order, and none on B's lane.
func (c *ksrCell) assertNoTerminalReservations(when string) {
	c.t.Helper()
	rows, err := c.core.eng.DB().DB.Query(`SELECT r.order_id, o.status, r.resource_kind, r.state,
		COALESCE(r.node_id, 0) FROM reservations r JOIN orders o ON o.id = r.order_id`)
	mustNil(c.t, err, "reservations")
	defer rows.Close()
	for rows.Next() {
		var oid, node int64
		var st, kind, state string
		mustNil(c.t, rows.Scan(&oid, &st, &kind, &state, &node), "scan reservation")
		if protocol.IsTerminal(protocol.Status(st)) {
			c.t.Errorf("%s: %s order %d still holds a %s reservation (%s) on node %q", when, st, oid, kind, state,
				c.nodeName(&node))
		}
		if c.laneB != nil && node == c.laneB.ID {
			c.t.Errorf("%s: order %d (%s) holds a %s reservation (%s) on B's lane", when, oid, st, kind, state)
		}
	}
	if c.laneB != nil && c.core.eng.Dispatcher().LaneLock().IsLocked(c.laneB.ID) {
		c.t.Errorf("%s: B's lane is still held", when)
	}
}

// cancel is the operator's CANCEL, confirmed, while the Bus carries the act
// to Core and its answer back: the changeover is cancelled once none of its
// own robots is in process at its positions, in the tap when Core's act
// cleared them. One not cleared then (a robot of its own carrying a bin it
// lifted, one Core sent home from its wait, or Core's answer later than the
// tap's wait on a loaded gate) is the door's pending notice, not a refusal:
// the fleet carries its plain orders and the robots sent home on, as it would
// with nobody touching anything, until the cancel finishes.
func (c *ksrCell) cancel() error {
	err := c.bus.Asking(func() error { return c.edge.Engine.CancelProcessChangeover(c.processID) })
	if !errors.Is(err, edgeengine.ErrCancelAwaitsCore) {
		return err
	}
	c.t.Logf("cancel: not finished in the tap; the fleet carries its own robots clear")
	c.driveUntil("the cancel finishes once its own robots are clear", func() bool {
		if _, err := c.edge.DB.GetActiveProcessChangeover(c.processID); errors.Is(err, sql.ErrNoRows) {
			return true // none open
		}
		c.fleetStep()
		c.sentHomeStep()
		return false
	})
	return nil
}

// caseEStore follows the cancel while B's refill is a dig whose first leg is
// carrying the blocker: the robot goes on storing the blocker, and that is
// all. The cascade ends the dig parent and every leg that has not lifted; the
// carrying leg stores the blocker where its dwell puts it; no return is
// ordered for it, whether or not a claim names its part (e and e-held alike).
// The cancel-return serves every other lift.
func (c *ksrCell) caseEStore() {
	c.t.Helper()
	d := c.dig
	if d.child == nil || d.blocker == 0 {
		c.notReached("case e saw no dig leg carrying the blocker")
	}
	db := c.core.eng.DB()

	// 1. The cascade ended the dig parent and the legs that had not lifted, and
	// left the carrying leg alone.
	c.eventually("the dig parent ends", func() bool {
		return protocol.IsTerminal(c.mustOrder(d.parentID).Status)
	})
	parent := c.mustOrder(d.parentID)
	c.t.Logf("case e: dig parent %d is %s", parent.ID, parent.Status)
	if parent.Status != protocol.StatusCancelled {
		c.t.Errorf("the dig parent %d ended %s, want cancelled", parent.ID, parent.Status)
	}
	for _, k := range d.kids {
		now := c.mustOrder(k.ID)
		c.t.Logf("case e: dig child %d (%s->%s) was %s at the cancel, now %s", k.ID,
			k.SourceNode, k.DeliveryNode, k.Status, now.Status)
		if k.ID == d.child.ID {
			if now.Status == protocol.StatusCancelled {
				c.t.Errorf("the carrying leg %d was cancelled: a robot holds its blocker, and the parent's "+
					"cancel must let it finish its store", k.ID)
			}
			continue
		}
		if !protocol.IsTerminal(k.Status) && now.Status != protocol.StatusCancelled {
			c.t.Errorf("dig child %d was %s at the cancel and ended %s, want cancelled", k.ID, k.Status, now.Status)
		}
	}

	// 2. The carrying leg stores the blocker: Core gives it somewhere to go and
	// the fleet carries it there.
	var leg *coreorders.Order
	c.driveUntil("the carrying leg stores the blocker", func() bool {
		c.fleetStep()
		leg = c.mustOrder(d.child.ID)
		return protocol.IsTerminal(leg.Status) || leg.Status == protocol.StatusDelivered
	})
	c.deck.set(d.robot, false, false)
	c.settle()
	leg = c.mustOrder(d.child.ID)
	if leg.Status == protocol.StatusCancelled || leg.Status == protocol.StatusFailed {
		c.t.Errorf("the carrying leg %d ended %s (%s), want its store finished", leg.ID, leg.Status, leg.ErrorDetail)
	}
	b, err := db.GetBin(d.blocker)
	mustNil(c.t, err, "blocker after its store")
	at := c.nodeName(b.NodeID)
	c.t.Logf("case e: leg %d ended %s; the blocker is at %s", leg.ID, leg.Status, at)
	if at == "_TRANSIT" || strings.HasPrefix(at, corebins.CarrierNodePrefix) {
		c.t.Errorf("the blocker is at %s after its leg stored it, want a slot", at)
	}

	// 3. No return was ordered for it.
	if rets := c.onDeckOrders(d.blocker); len(rets) != 0 {
		c.t.Errorf("the stored blocker has %d return order(s), want none", len(rets))
	}
	for _, r := range c.recoveryRows(d.blocker) {
		if strings.HasPrefix(r, "carried_bin_return_") {
			c.t.Errorf("the carried-bin watch decided on the stored blocker: %s", r)
		}
	}

	// 4. End state of the episode.
	c.tick()
	c.assertNothingCarried("after the store")
	c.assertNoTerminalReservations("after the store")
}

// registerEdge sends the Edge's edge.register with the schema version its
// migrations left, the message the Edge's heartbeater sends at startup
// (messaging.Heartbeater), over the cell's bus.
func (c *ksrCell) registerEdge() {
	c.t.Helper()
	env, err := protocol.NewDataEnvelope(protocol.SubjectEdgeRegister,
		protocol.Address{Role: protocol.RoleEdge, Station: "edge.test"}, protocol.Address{Role: protocol.RoleCore},
		&protocol.EdgeRegister{SchemaVersion: c.edge.DB.AppliedSchemaVersion()})
	mustNil(c.t, err, "edge.register")
	raw, err := env.Encode()
	mustNil(c.t, err, "encode edge.register")
	_, err = c.edge.DB.EnqueueOutbox(raw, protocol.SubjectEdgeRegister)
	mustNil(c.t, err, "send edge.register")
}

// askNodeList is the Edge asking Core for its node list, as the heartbeater
// does at boot (sendNodeListRequest); the reply lands at the next settle.
func (c *ksrCell) askNodeList() {
	c.t.Helper()
	env, err := protocol.NewDataEnvelope(protocol.SubjectNodeListRequest,
		protocol.Address{Role: protocol.RoleEdge, Station: "edge.test"}, protocol.Address{Role: protocol.RoleCore},
		&protocol.NodeListRequest{})
	mustNil(c.t, err, "node list request")
	raw, err := env.Encode()
	mustNil(c.t, err, "encode node list request")
	_, err = c.edge.DB.EnqueueOutbox(raw, protocol.SubjectNodeListRequest)
	mustNil(c.t, err, "send node list request")
}
