// The press scenario matrix, carried end to end across the two modules: every
// swap mode × every case of the swap chain × both roles × flipped and
// unflipped, each cell that does not exist listed with why. Each cell is forced
// into its state (Core's rows, the Edge's orders) rather than waited for, and
// read at both ends: the Edge's rows, Core's rows and queue codes, and where
// the bins end up. Every cell is the plain keep-staged recovery cell with its
// claims on Core's mirror and the Edge's inventory sink wired, so a delivery
// that does not bind fails it. The cases:
//
//	vacant            a vacant dependent position: the swap alone, and Core
//	                  fetches the bin the position does not hold
//	coming            a bin already on its way there: the swap held behind it
//	                  (waiting_for_outside)
//	wrong             a wrong bin on the on-deck: the swap held while Core
//	                  takes the bin home (waiting_for_outside), then fetched for
//	wrong-at-nothing  consume: the part's carrier counted at nothing
//	marker            a bare marker on the on-deck, which has no home: the swap
//	                  held until a person moves it
//	dry               the role's market dry: the swap queues
//	                  (waiting_for_material) and goes when stock lands
//	double            a double tap: the second refused, one set of orders
//	cold              a produce line with nothing counted: refused
//	changeover        a changeover into a vacant press: each position an Add
//	unchanged         an Unchanged changeover with a vacant on-deck
//
//go:build docker

package scenarios

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"

	"shingocore/dispatch"
	corebins "shingocore/store/bins"
	coreorders "shingocore/store/orders"

	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	edgemessaging "shingoedge/messaging"
	edgeorders "shingoedge/orders"
	"shingoedge/store/processes"
	edgeuop "shingoedge/uop"
)

// ── the table ───────────────────────────────────────────────────────────────

// pmRow is one cell of the matrix: a mode, a role, the flip and a case.
type pmRow struct {
	mode    protocol.SwapMode
	role    protocol.ClaimRole
	flipped bool
	cs      pmCase
}

func (r pmRow) name() string {
	flip := "unflipped"
	if r.flipped {
		flip = "flipped"
	}
	return fmt.Sprintf("%s/%s/%s/%s", r.mode, r.role, flip, r.cs.name)
}

func (r pmRow) press() bool { return r.mode == protocol.SwapModeTwoRobotPressIndex }

// pmCase is one case of the swap chain. na says why the case does not exist
// in a row ("" where it runs); run forces the state and asserts the outcome.
type pmCase struct {
	name string
	na   func(r pmRow) string
	run  func(p *pmCell)
}

// The reasons a cell does not exist. Each is a fact of the code.
// PIN: TestScenario_PressMatrix_TheCellsThatDoNotExist holds the structural ones.
const (
	pmNoDependent = "a dependent position exists only on a press: NodeClaim.DependentPositions is nil " +
		"off two_robot_press_index, so no step lifts anywhere but at the line"
	pmNoOnDeckSeq = "sequential has no on-deck: its swap lifts only at the line (its partner is a line of " +
		"its own claim, DependentPositions nil)"
	pmNoOnDeck = "no on-deck off a press: the swap lifts only at the line (DependentPositions nil), so " +
		"a carrier standing elsewhere is no step of it"
	pmNoMarker = "the marker is press-index only: a marker on an on-deck needs an on-deck"
	pmFlipOnly = "the flip (refill_by Robot 2) is press-index only: it shapes only " +
		"BuildTwoRobotPressIndexSwapSteps, and every other mode's swap is the same either way"
	pmFlipNoIndex = "the flip shapes only the press's index swap; a changeover into a vacant press plans " +
		"each position an Add (a plain delivery), which the flip does not shape, and the outgoing mode " +
		"has no flip"
	pmFlipVacantPress = "a changeover into a vacant press plans each position an Add (a plain delivery), " +
		"the same flipped or not: the outgoing press's flip shapes only its changeover swap, and into a " +
		"vacant press there is none (pmPressFlipShapesNothing)"
	pmFlipColdNoSwap = "the flip shapes only the press's index swap, and a request with nothing counted is " +
		"refused before a swap is planned"
	pmNoCountGate = "consume has no count gate: the count check is the finalizing produce request's " +
		"(produceRequest, \"no parts to finalize\")"
	pmAtNothingConsume = "the at-nothing carrier is consume's (D4.3: a carrier of the part counted at " +
		"nothing does not hold the part); a produce on-deck's stamped carrier is the wrong row's rule"
)

// naOnDeck is the reason a case about the on-deck does not exist in a mode.
func naOnDeck(r pmRow) string {
	switch {
	case r.mode == protocol.SwapModeSequential:
		return pmNoOnDeckSeq
	case !r.press():
		return pmNoOnDeck
	}
	return ""
}

// naFlip is the reason a flipped row off a press does not exist.
func naFlip(r pmRow) string {
	if r.flipped && !r.press() {
		return pmFlipOnly
	}
	return ""
}

var pmCases = []pmCase{
	{name: "vacant", run: pmVacant, na: func(r pmRow) string {
		if !r.press() {
			return pmNoDependent
		}
		return ""
	}},
	{name: "coming", run: pmComing, na: func(r pmRow) string {
		if !r.press() {
			return pmNoDependent
		}
		return ""
	}},
	{name: "wrong", run: pmWrong, na: naOnDeck},
	{name: "wrong-at-nothing", run: pmWrongAtNothing, na: func(r pmRow) string {
		if s := naOnDeck(r); s != "" {
			return s
		}
		if r.role == protocol.ClaimRoleProduce {
			return pmAtNothingConsume
		}
		return ""
	}},
	{name: "marker", run: pmMarker, na: func(r pmRow) string {
		if !r.press() {
			return pmNoMarker
		}
		return ""
	}},
	{name: "dry", run: pmDry, na: naFlip},
	{name: "double", run: pmDouble, na: naFlip},
	{name: "cold", run: pmCold, na: func(r pmRow) string {
		if s := naFlip(r); s != "" {
			return s
		}
		if r.role == protocol.ClaimRoleConsume {
			return pmNoCountGate
		}
		if r.flipped {
			return pmFlipColdNoSwap
		}
		return ""
	}},
	{name: "changeover", run: pmChangeoverIntoVacant, na: func(r pmRow) string {
		switch {
		case r.flipped && !r.press():
			return pmFlipNoIndex
		case r.flipped:
			return pmFlipVacantPress
		}
		return ""
	}},
	{name: "unchanged", run: pmUnchanged, na: naOnDeck},
}

// pmRows is every cell of the matrix, the ones that do not exist with them.
func pmRows() []pmRow {
	var rows []pmRow
	for _, mode := range protocol.ConfigurableSwapModes() {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
			for _, flipped := range []bool{false, true} {
				for _, cs := range pmCases {
					rows = append(rows, pmRow{mode: mode, role: role, flipped: flipped, cs: cs})
				}
			}
		}
	}
	return rows
}

// TestScenario_PressMatrix runs every cell of the matrix that exists and
// lists, as a skip with its reason, every one that does not.
//
// THE CELLS RUN IN PARALLEL, as the keep-staged recovery cells do and for the
// same reason: each builds its own Core, Edge, databases and reconciler clock
// (kickClock), so no two share anything but the Postgres server.
func TestScenario_PressMatrix(t *testing.T) {
	t.Parallel()
	for _, r := range pmRows() {
		t.Run(r.name(), func(t *testing.T) {
			if why := r.cs.na(r); why != "" {
				t.Skip("does not exist: " + why)
			}
			t.Parallel()
			started := time.Now()
			defer func() { t.Logf("cell %s ran %s", r.name(), time.Since(started).Round(time.Second)) }()
			r.cs.run(newPmCell(t, r))
		})
	}
}

// TestScenario_PressMatrix_TheCellsThatDoNotExist pins the structural reasons
// the matrix gives for the cells it skips: off a press there is no dependent
// position (so no on-deck, no wrong carrier or marker on one), the flip changes
// no step of any swap but the press's, and on a press it shapes nothing a
// changeover into a vacant press makes (pmPressFlipShapesNothing).
func TestScenario_PressMatrix_TheCellsThatDoNotExist(t *testing.T) {
	t.Parallel()
	node := &processes.Node{Name: ksrLine}
	for _, mode := range protocol.ConfigurableSwapModes() {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
			claim := func(flipped bool) *processes.NodeClaim {
				return &processes.NodeClaim{CoreNodeName: ksrLine, Role: role, SwapMode: mode, PayloadCode: ksrPartA,
					InboundSource: ksrMktA, InboundStaging: ksrSpot, OutboundStaging: ksrOutStg,
					OutboundDestination: ksrDest, PairedCoreNode: ksrDeck, RefillBy: refillFor(flipped)}
			}
			dep := claim(false).DependentPositions()
			if mode == protocol.SwapModeTwoRobotPressIndex {
				if !slices.Equal(dep, []string{ksrDeck}) {
					t.Errorf("%s/%s: dependent positions %v, want [%s]", mode, role, dep, ksrDeck)
				}
			} else if len(dep) != 0 {
				t.Errorf("%s/%s: dependent positions %v with a paired name, want none off a press", mode, role, dep)
			}
			plain, err := edgeengine.BuildSwapDispatch(node, claim(false))
			mustNil(t, err, string(mode)+" unflipped swap")
			flipped, err := edgeengine.BuildSwapDispatch(node, claim(true))
			mustNil(t, err, string(mode)+" flipped swap")
			same := reflect.DeepEqual(plain, flipped)
			if mode == protocol.SwapModeTwoRobotPressIndex && same {
				t.Errorf("%s/%s: the flip changed no step of the press's swap", mode, role)
			}
			if mode != protocol.SwapModeTwoRobotPressIndex && !same {
				t.Errorf("%s/%s: the flip changed the swap of a mode that is not a press", mode, role)
			}
			if mode == protocol.SwapModeTwoRobotPressIndex {
				pmPressFlipShapesNothing(t, role, claim)
			}
		}
	}
}

// pmPressFlipShapesNothing pins what the press's flip does not shape, on the
// Edge's own pure planners and the cell's claims, no database: a changeover
// into the vacant press (both positions' seats recording their carriers gone, B
// a carrier type of its own). Every position is swapped on its own, the same
// flipped or not: a position's own swap has no index for the flip to shape.
func pmPressFlipShapesNothing(t *testing.T, role protocol.ClaimRole, claim func(flipped bool) *processes.NodeClaim) {
	t.Helper()
	// Vacant by the seat and by Core's record.
	vacant := func(string) edgeengine.NodeState {
		return edgeengine.NodeState{Seat: edgeengine.SeatEmpty, Empty: true}
	}
	into := func(flipped bool) []edgeengine.ChangeoverNodeDiff {
		a, b := claim(flipped), claim(flipped)
		b.PayloadCode, b.InboundSource = ksrPartB, ksrMktB
		diffs := edgeengine.DiffStyleClaims([]processes.NodeClaim{*a}, []processes.NodeClaim{*b})
		diffs = edgeengine.PlanPressPositions(diffs, []protocol.PayloadBinTypeInfo{
			{PayloadCode: ksrPartA, BinTypeCode: "KSR-TYPE-A"}, {PayloadCode: ksrPartB, BinTypeCode: "KSR-TYPE-B"}}, vacant)
		// The flip itself is the one field the two plans are let differ by.
		for i := range diffs {
			for _, c := range []**processes.NodeClaim{&diffs[i].FromClaim, &diffs[i].ToClaim} {
				if *c != nil {
					masked := **c
					masked.RefillBy = refillFor(false)
					*c = &masked
				}
			}
		}
		return diffs
	}
	show := func(diffs []edgeengine.ChangeoverNodeDiff) []string {
		var out []string
		for _, d := range diffs {
			out = append(out, fmt.Sprintf("%s %s from %v to %v", d.CoreNodeName, d.Situation, d.FromClaim, d.ToClaim))
		}
		return out
	}
	plain, flipped := into(false), into(true)
	at := map[string]edgeengine.ChangeoverSituation{}
	for _, d := range plain {
		at[d.CoreNodeName] = d.Situation
	}
	want := map[string]edgeengine.ChangeoverSituation{ksrLine: edgeengine.SituationSwap, ksrDeck: edgeengine.SituationSwap}
	if len(plain) != len(want) || !reflect.DeepEqual(at, want) {
		t.Errorf("%s: a changeover into the vacant press plans %v, want a swap at each position", role, show(plain))
	}
	if !reflect.DeepEqual(plain, flipped) {
		t.Errorf("%s: the flip changed the plan of a changeover into the vacant press:\n flipped   %v\n unflipped %v",
			role, show(flipped), show(plain))
	}
}

// ── the cell ────────────────────────────────────────────────────────────────

// pmCell is a matrix row's cell: the plain keep-staged recovery cell, with
// what the row reads besides.
type pmCell struct {
	*ksrCell
	r pmRow
	// deckID is the paired position's process node, where a case gives it one
	// (deckNode); 0 otherwise.
	deckID int64

	mu       sync.Mutex
	notBound []string
}

// newPmCell builds a row's cell: the plain cell of the row's mode and role,
// mirrored at Core and its demand episodes, no spare on the spot, flipped as the row is, the Edge's
// inventory sink wired, and the line with parts counted (a count a produce
// request will finalize). The dry case's market is stocked with nothing, the
// Unchanged case's style B claims what A claims, and the changeover case's
// style B is a press.
func newPmCell(t *testing.T, r pmRow) *pmCell {
	t.Helper()
	o := ksrOpts{role: r.role, mode: r.mode, plain: true, mirror: true, episodes: true, bareSpot: true, flipped: r.flipped}
	switch r.cs.name {
	case "dry":
		o.dryA = true
	case "unchanged":
		o.sameB = true
	case "changeover":
		// Into a press: from a press of another part and carrier, or across
		// modes from any other (the press positions' one pass, PlanPressPositions).
		o.modeB = protocol.SwapModeTwoRobotPressIndex
	}
	p := &pmCell{ksrCell: newKsrCell(t, o), r: r}
	// The landing binds through the seat's count writer, which the harness
	// leaves unwired: wired, as in the plant (send_back_test.go).
	p.edge.Engine.SetInventoryDeltaSink(edgeuop.New(p.edge.DB, "edge.test", p.edge.DB, p.edge.DB))
	p.edge.Engine.Events.SubscribeTypes(func(evt edgeengine.Event) {
		if a, ok := evt.Payload.(edgeengine.DeliveredNotBoundEvent); ok {
			p.mu.Lock()
			p.notBound = append(p.notBound, a.CoreNodeName)
			p.mu.Unlock()
		}
	}, edgeengine.EventDeliveredNotBound)
	p.counted(30)
	return p
}

// counted sets the line's count of parts.
func (p *pmCell) counted(n int) {
	p.t.Helper()
	mustNil(p.t, p.edge.DB.SetProcessNodeRuntime(p.nodeID, &p.claimA, n), fmt.Sprintf("the line counts %d", n))
	p.settle()
}

// tap is one tap of the role's request button: the material request on a
// consume line, the produce request on a produce line.
func (p *pmCell) tap() (*edgeengine.NodeOrderResult, error) {
	if p.role == protocol.ClaimRoleProduce {
		return p.edge.Engine.RequestProduceSwap(p.nodeID, 0)
	}
	return p.edge.Engine.RequestNodeMaterial(p.nodeID, 1)
}

// mustTap is a tap the cell expects to be taken.
func (p *pmCell) mustTap(label string) {
	p.t.Helper()
	if _, err := p.tap(); err != nil {
		p.dump(label + " refused")
		p.t.Fatalf("%s refused: %v", label, err)
	}
}

// refusedTap is a tap the cell expects to be refused: it returns an error
// that names why, and no order is made.
func (p *pmCell) refusedTap(label, why string) {
	p.t.Helper()
	before := p.lastID()
	_, err := p.tap()
	p.tick()
	made := p.newRows(before)
	if err == nil || len(made) != 0 {
		p.dump(label)
		p.t.Fatalf("%s: err=%v and %d orders made, want a refusal and none", label, err, len(made))
	}
	if why != "" && !strings.Contains(err.Error(), why) {
		p.t.Errorf("%s: refused with %q, want it to say %q", label, err, why)
	}
	p.t.Logf("%s: refused: %v", label, err)
}

// legsWant is how many legs a swap of the row's mode makes.
func (p *pmCell) legsWant() int {
	if p.mode == protocol.SwapModeSingleRobot || p.mode == protocol.SwapModeSequential {
		return 1
	}
	return 2
}

// ── what a tap made ─────────────────────────────────────────────────────────

// pmMade is one tap's orders at the Edge: the swap's legs, and any other.
type pmMade struct{ legs, other []domain.Order }

// read sorts every order made after before.
func (p *pmCell) read(before int64) pmMade {
	var m pmMade
	for _, o := range p.newRows(before) {
		if o.OrderType == protocol.OrderTypeComplex {
			m.legs = append(m.legs, o)
		} else {
			m.other = append(m.other, o)
		}
	}
	return m
}

// theSwap is one tap's orders where the tap makes its swap's legs and nothing
// else, whatever the paired position holds: what stands there is Core's to see
// to.
func (p *pmCell) theSwap(label string, before int64) []domain.Order {
	p.t.Helper()
	m := p.read(before)
	if len(m.legs) != p.legsWant() || len(m.other) != 0 {
		p.dump(label)
		p.t.Fatalf("%s: %d legs and %d other orders, want %d legs and nothing else", label, len(m.legs),
			len(m.other), p.legsWant())
	}
	return m.legs
}

// takeHomes is every order Core made of its own to take a bin off a position
// the line is fed from.
func (p *pmCell) takeHomes() []*coreorders.Order {
	p.t.Helper()
	all, err := p.core.eng.DB().ListOrders("", 200)
	mustNil(p.t, err, "Core's orders")
	return slices.DeleteFunc(all, func(o *coreorders.Order) bool {
		return !strings.HasPrefix(o.EdgeUUID, dispatch.SpareEdgeUUIDPrefix)
	})
}

// held asserts every leg is held at Core with no vendor order and the given
// queue code.
func (p *pmCell) held(label string, legs []domain.Order, code protocol.QueueCode) {
	p.t.Helper()
	for _, l := range legs {
		co := p.coreOf(l)
		if co.VendorOrderID != "" {
			p.dump(label)
			p.t.Fatalf("%s: swap leg %d went to the fleet (%s), want it held", label, l.ID, co.Status)
		}
		if co.QueueCode != string(code) {
			p.dump(label)
			p.t.Errorf("%s: swap leg %d is held as %q (%s: %q) at Core, want %q", label, l.ID, co.QueueCode,
				co.QueueCause, co.QueueReason, code)
		}
	}
}

// finish carries plain orders to their end: the fleet moves them, the
// operator confirms a delivered one, and each ends confirmed at Core.
func (p *pmCell) finish(label string, os ...domain.Order) {
	p.t.Helper()
	p.driveUntil(label+": done at both ends", func() bool {
		p.fleetStep()
		done := true
		for _, o := range os {
			if p.edgeRow(o.ID).Status == protocol.StatusDelivered {
				mustNil(p.t, p.edge.Engine.OrderManager().ConfirmDelivery(o.ID, 1), "confirm")
			}
			if !protocol.IsTerminal(p.edgeRow(o.ID).Status) || !protocol.IsTerminal(p.coreOf(o).Status) {
				done = false
			}
		}
		return done
	})
	for _, o := range os {
		if s := p.coreOf(o).Status; s != protocol.StatusConfirmed {
			p.t.Errorf("%s: order %d (%s %s->%s) ended %s at Core, want confirmed", label, o.ID, o.OrderType,
				o.SourceNode, o.DeliveryNode, s)
		}
	}
}

// ── what stands where ───────────────────────────────────────────────────────

// put forces a carrier onto a node in Core's rows: a bin of type bt, with
// part counted at uop when part is set (a carrier holding the part), an
// empty when it is not. The Edge's bins table gets it on the next push.
func (p *pmCell) put(node, label string, bt int64, part string, uop int) *corebins.Bin {
	p.t.Helper()
	coreDB := p.core.eng.DB()
	at, err := coreDB.GetNodeByName(node)
	mustNil(p.t, err, "node "+node)
	b := &corebins.Bin{BinTypeID: bt, Label: label, NodeID: &at.ID, Status: "available"}
	mustNil(p.t, coreDB.CreateBin(b), "bin "+label)
	if part != "" {
		mustNil(p.t, coreDB.SetBinManifest(b.ID, `{"items":[]}`, part, uop), "manifest "+label)
		mustNil(p.t, coreDB.ConfirmBinManifest(b.ID, ""), "confirm "+label)
	}
	p.bus.PushBins()
	p.settle()
	return b
}

// right forces the role's index carrier onto the paired position: a full of
// A on a consume press, an empty of A's carrier on a produce press.
func (p *pmCell) right() *corebins.Bin {
	if p.role == protocol.ClaimRoleProduce {
		return p.put(ksrDeck, "KSR-A-DECK", p.typeA.ID, "", 0)
	}
	return p.put(ksrDeck, "KSR-A-DECK", p.typeA.ID, ksrPartA, 40)
}

// stock lands what the line needs in A's market, on a free slot: a full of A
// for consume, an empty of A's carrier for produce.
func (p *pmCell) stock(label string) *corebins.Bin {
	p.t.Helper()
	var slot string
	mustNil(p.t, p.core.eng.DB().QueryRow(`SELECT n.name FROM nodes n WHERE n.parent_id = $1
		AND NOT EXISTS (SELECT 1 FROM bins b WHERE b.node_id = n.id) ORDER BY n.name LIMIT 1`, p.mktA.ID).Scan(&slot),
		"a free slot of A's market")
	if p.role == protocol.ClaimRoleProduce {
		return p.put(slot, label, p.typeA.ID, "", 0)
	}
	return p.put(slot, label, p.typeA.ID, ksrPartA, 40)
}

// at is where a bin stands, by Core's rows.
func (p *pmCell) at(id int64) string {
	p.t.Helper()
	b, err := p.core.eng.DB().GetBin(id)
	mustNil(p.t, err, fmt.Sprintf("bin %d", id))
	return p.nodeName(b.NodeID)
}

// binOf is the bin a Core order carried.
func (p *pmCell) binOf(o domain.Order) int64 {
	p.t.Helper()
	co := p.coreOf(o)
	if coreCart(co) == nil {
		p.dump("no bin")
		p.t.Fatalf("order %d (%s %s->%s) names no bin at Core", o.ID, o.OrderType, o.SourceNode, o.DeliveryNode)
	}
	return *coreCart(co)
}

// lineBinOut asserts the line's old bin went to the outbound and one bin
// stands on the line (and, on a press, one on the paired position).
func (p *pmCell) lineBinOut(label string) {
	p.t.Helper()
	bins, err := p.core.eng.DB().ListBins()
	mustNil(p.t, err, "bins")
	on := map[string]int{}
	for _, b := range bins {
		where := p.nodeName(b.NodeID)
		on[where]++
		if b.Label == "KSR-LINE-BIN" && !strings.HasPrefix(where, ksrDest) {
			p.t.Errorf("%s: the line's old bin is at %q, want the outbound %s", label, where, ksrDest)
		}
	}
	wantDeck := 0
	if p.press() {
		wantDeck = 1
	}
	if on[ksrLine] != 1 || on[ksrDeck] != wantDeck {
		p.dump(label)
		p.t.Errorf("%s: bins on the line %d and on the paired position %d, want 1 and %d", label, on[ksrLine],
			on[ksrDeck], wantDeck)
	}
}

func (p *pmCell) press() bool { return p.r.press() }

// settled is the cell left alone after its case: nothing live at either end,
// no bin claimed, and every delivery bound by its landing.
func (p *pmCell) settled(label string) {
	p.t.Helper()
	p.quiet()
	for _, o := range p.live() {
		p.t.Errorf("%s: Edge order %d (%s %s->%s) left %s: %q", label, o.ID, o.OrderType, o.SourceNode,
			o.DeliveryNode, o.Status, o.QueueReason)
	}
	active, err := p.core.eng.DB().ListActiveOrders()
	mustNil(p.t, err, "core active orders")
	for _, o := range active {
		p.t.Errorf("%s: Core order %d (%s %s->%s) left %s (cause %q: %s)", label, o.ID, o.OrderType, o.SourceNode,
			o.DeliveryNode, o.Status, o.QueueCause, o.QueueReason)
	}
	bins, err := p.core.eng.DB().ListBins()
	mustNil(p.t, err, "bins")
	for _, b := range bins {
		if b.ClaimedBy != nil {
			p.t.Errorf("%s: bin %s at %s still claimed by order %d", label, b.Label, p.nodeName(b.NodeID), *b.ClaimedBy)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.notBound) != 0 {
		p.t.Errorf("%s: deliveries not bound at %v", label, p.notBound)
	}
	if p.t.Failed() {
		p.dump(label)
	}
}

// ── the press cases ─────────────────────────────────────────────────────────

// vacantDeckSwap is case 1's tap and run on a press whose paired position is
// vacant: the swap alone, its legs with the fleet at once (Core fetches the
// index leg a bin from the claim's source), and nothing for the position.
func (p *pmCell) vacantDeckSwap(label string) {
	p.t.Helper()
	_, fast := p.swap(label, func() {
		before := p.lastID()
		p.mustTap(label)
		p.theSwap(label, before)
	})
	if !fast {
		p.t.Errorf("%s: the swap waited, want it sent as Core reads it: stock stands at the source", label)
	}
	if made := p.takeHomes(); len(made) != 0 {
		p.t.Errorf("%s: Core made %d take-homes, want none: the position held nothing", label, len(made))
	}
	p.lineBinOut(label)
}

func pmVacant(p *pmCell) {
	p.vacantDeckSwap("one tap, the paired position vacant")
	p.settled("the end")
}

// pmComing: a bin already in flight to the paired position, as a person or
// Robot 3 sends one (a move of a full for consume, a retrieve of an empty for
// produce), with the fleet and moving. The swap is held behind the bin coming
// (waiting_for_outside: Core's CarrierComingTo), then runs.
func pmComing(p *pmCell) {
	nodeID := p.nodeID
	var first *domain.Order
	var err error
	if p.role == protocol.ClaimRoleProduce {
		first, err = p.edge.Engine.OrderManager().CreateRetrieveOrder(edgeorders.RetrieveSpec{Process: &nodeID,
			Delivery: ksrDeck, Source: ksrMktA, Payload: ksrPartA, Quantity: 1, Empty: true, Origin: edgeorders.Origin{}})
	} else {
		first, err = p.edge.Engine.OrderManager().CreateMoveOrder(&nodeID, 1, ksrMktA, ksrDeck, false,
			edgeorders.Origin{})
	}
	mustNil(p.t, err, "the bin already in flight")
	coming := *first
	p.eventually("the bin's order with the fleet", func() bool { return p.coreOf(coming).VendorOrderID != "" })
	p.drive(p.coreOf(coming), "RUNNING")

	label := "one tap, a carrier coming to the paired position"
	p.swap(label, func() {
		before := p.lastID()
		p.mustTap(label)
		p.tick()
		p.held(label, p.theSwap(label, before), protocol.QueueWaitingForOutside)
	})
	p.finish(label+": the bin already in flight", coming)
	if at := p.at(p.binOf(coming)); at != ksrLine {
		p.t.Errorf("%s: the carrier that was coming is at %q, want indexed onto the line %s", label, at, ksrLine)
	}
	p.lineBinOut(label)
	p.settled("the end")
}

// wrongDeckSwap is a wrong bin forced onto the paired position and one tap: the
// swap alone, held while the bin stands there (waiting_for_outside), and one
// order of Core's own that takes the bin home. The position bare, Core fetches
// the index leg another bin and the swap runs.
func (p *pmCell) wrongDeckSwap(label string, wrong *corebins.Bin, home string) {
	p.t.Helper()
	p.swap(label, func() {
		before := p.lastID()
		p.mustTap(label)
		p.tick()
		p.held(label, p.theSwap(label, before), protocol.QueueWaitingForOutside)
		made := p.takeHomes()
		if len(made) != 1 || made[0].SourceNode != ksrDeck || coreCart(made[0]) == nil || *coreCart(made[0]) != wrong.ID {
			p.dump(label)
			p.t.Fatalf("%s: Core made %d take-homes, want one, of bin %d off %s", label, len(made), wrong.ID, ksrDeck)
		}
	})
	if made := p.takeHomes(); len(made) != 1 || made[0].Status != protocol.StatusConfirmed {
		p.t.Errorf("%s: Core made %d take-homes, want the one, confirmed", label, len(made))
	}
	if at := p.at(wrong.ID); !strings.HasPrefix(at, home) {
		p.t.Errorf("%s: the wrong bin %s is at %q, want its home %s", label, wrong.Label, at, home)
	}
	p.lineBinOut(label)
}

// pmWrong: another part's carrier on the paired position (a B bin, full of
// B): wrong for both roles (consume, it does not hold the claim's part;
// produce, it holds a part).
func pmWrong(p *pmCell) {
	wrong := p.put(ksrDeck, "KSR-WRONG", p.typeB.ID, ksrPartB, 40)
	home := ksrMktB // where B's lines draw it from
	if p.role == protocol.ClaimRoleProduce {
		home = ksrDest // where a finished full of B goes
	}
	p.wrongDeckSwap("one tap, another part's carrier on the paired position", wrong, home)
	p.settled("the end")
}

// pmWrongAtNothing: consume, A's carrier stamped with A and counted at
// nothing on the paired position. It does not hold the part, so it goes home by
// its part, like any wrong bin.
func pmWrongAtNothing(p *pmCell) {
	wrong := p.put(ksrDeck, "KSR-WRONG", p.typeA.ID, ksrPartA, 0)
	p.wrongDeckSwap("one tap, the part's carrier at nothing on the paired position", wrong, ksrMktA)
	p.settled("the end")
}

// pmMarker: a bare marker cart (bin_types.bare_of set: A's carrier's marker) on
// the paired position: wrong for either role, and no claim names a place for
// it. The swap waits and says so; a person takes the cart off, and the same
// press goes.
func pmMarker(p *pmCell) {
	marker, err := p.core.eng.DB().EnsureBareMarker(p.typeA.ID)
	mustNil(p.t, err, "A's carrier's bare marker")
	wrong := p.put(ksrDeck, "KSR-MARKER", marker, "", 0)
	label := "one tap, a bare marker on the paired position"
	p.swap(label, func() {
		before := p.lastID()
		p.mustTap(label)
		p.tick()
		legs := p.theSwap(label, before)
		p.held(label, legs, protocol.QueueWaitingForOutside)
		const say = "Bin KSR-MARKER on " + ksrDeck + " has nowhere to go. Move it by hand."
		for _, l := range legs {
			if got := p.edgeRow(l.ID).QueueReason; got != say {
				p.t.Errorf("%s: leg %d reads %q at the station, want %q", label, l.ID, got, say)
			}
		}
		slot, err := p.core.eng.DB().GetNodeByName(ksrDest + "-1")
		mustNil(p.t, err, "a slot of the outbound destination")
		p.moveByHand(wrong, slot.ID, "the marker off")
	})
	if made := p.takeHomes(); len(made) != 0 {
		p.t.Errorf("%s: Core made %d take-homes, want none", label, len(made))
	}
	p.lineBinOut(label)
	p.settled("the end")
}

// ── every mode ──────────────────────────────────────────────────────────────

// pmDry: the role's market holds none of what the line needs (dryA), the
// line and a press's paired position ready. One tap makes the swap, and Core
// queues it on waiting_for_material; a second tap is refused while it waits
// and nothing re-arms over Core's scanner passes; stock landing in the market
// lets it go, and it runs to the end.
//
// A sequential swap is its removal, which sources nothing: the removal goes,
// and the backfill its release at the line makes is what queues
// (pmDrySequential).
func pmDry(p *pmCell) {
	if p.mode == protocol.SwapModeSequential {
		pmDrySequential(p)
		return
	}
	if p.press() {
		p.right()
	}
	label := "one tap, the market dry"
	var landed *corebins.Bin
	p.swap(label, func() {
		before := p.lastID()
		p.mustTap(label)
		p.tick()
		legs := p.theSwap(label, before)
		p.held(label, legs, protocol.QueueWaitingForMaterial)
		p.refusedTap("a second tap while the swap waits for material", "")
		after := p.lastID()
		for range 3 {
			p.tick()
		}
		if again := p.newRows(after); len(again) != 0 {
			p.dump(label)
			p.t.Fatalf("%s: %d orders made over Core's scanner passes, want none: nothing re-arms", label, len(again))
		}
		p.held(label+": after Core's scanner passes", legs, protocol.QueueWaitingForMaterial)
		landed = p.stock("KSR-A-LANDED")
	})
	want := ksrLine
	if p.press() {
		// The landed carrier is the refill: it is set on the paired position,
		// behind the carrier the index took onto the line.
		want = ksrDeck
	}
	if at := p.at(landed.ID); at != want {
		p.t.Errorf("the carrier that landed in the market is at %q, want %s", at, want)
	}
	p.lineBinOut("the swap after the stock landed")
	p.settled("the end")
}

// pmDrySequential: the removal goes to the fleet at once (it sources
// nothing); its release at the line makes the backfill, which Core queues on
// waiting_for_material; a second tap is refused; the stock lands and the
// backfill brings it.
func pmDrySequential(p *pmCell) {
	label := "one tap, the market dry"
	removal := p.seqRemoval(label, func(*ksrCell) error {
		_, err := p.tap()
		return err
	})
	if co := p.coreOf(removal); co.QueueCode != "" {
		p.t.Logf("%s: the removal reads %q at Core before the fleet takes it", label, co.QueueCode)
	}
	p.seqAtTheLine(label, removal)
	backfill := p.seqRelease(label, removal)
	p.eventually(label+": the backfill queued for material", func() bool {
		co := p.coreOf(backfill)
		return co.VendorOrderID == "" && co.QueueCode == string(protocol.QueueWaitingForMaterial)
	})
	p.refusedTap("a second tap while the backfill waits for material", "")
	after := p.lastID()
	for range 3 {
		p.tick()
	}
	if again := p.newRows(after); len(again) != 0 {
		p.dump(label)
		p.t.Fatalf("%s: %d orders made over Core's scanner passes, want none", label, len(again))
	}
	p.held(label+": the backfill after Core's scanner passes", []domain.Order{backfill},
		protocol.QueueWaitingForMaterial)
	landed := p.stock("KSR-A-LANDED")
	p.seqLand(label, removal, backfill)
	p.seqConfirm(label, removal, backfill)
	if at := p.at(landed.ID); at != ksrLine {
		p.t.Errorf("the carrier that landed in the market is at %q, want the line %s", at, ksrLine)
	}
	p.lineBinOut("the cycle after the stock landed")
	p.settled("the end")
}

// pmDouble: two taps, the second at once. The second is refused while the
// first swap is live, and the first makes exactly one swap, which runs to the
// end. A press's paired position is vacant.
func pmDouble(p *pmCell) {
	label := "a double tap"
	p.swap(label, func() {
		before := p.lastID()
		p.mustTap(label + ": the first")
		p.refusedTap(label+": the second", "already sent, waiting for Core")
		p.theSwap(label, before)
	})
	p.lineBinOut(label)
	p.settled("the end")
}

// pmCold: a produce line whose bin counts nothing. The finalizing tap is
// refused, whatever the mode and whatever a press's paired position holds: it
// is vacant here, and the station offers the empty-bin request instead.
func pmCold(p *pmCell) {
	// A person lifts the line's bin off and sets it back: its landing binds it.
	bin, err := p.core.eng.DB().GetBin(p.lineBin())
	mustNil(p.t, err, "the line's bin")
	slot, err := p.core.eng.DB().GetNodeByName(ksrDest + "-1")
	mustNil(p.t, err, "a slot of the outbound destination")
	line := *bin.NodeID
	p.moveByHand(bin, slot.ID, "the line's bin off")
	bin, err = p.core.eng.DB().GetBin(bin.ID)
	mustNil(p.t, err, "the bin set aside")
	p.moveByHand(bin, line, "the line's bin back")
	p.settle()
	p.counted(0)
	p.refusedTap("one tap, nothing counted", "no parts to finalize")
	p.settled("the end")
}

// ── the changeovers ─────────────────────────────────────────────────────────

// deckNode gives the paired position a process node with a runtime row, as
// the plant gives a changeover's participant one (an unresolved participant
// gets no order: BuildChangeoverPlanReporting), and publishes the claims again
// so Core's mirror names it a position of this station.
func (p *pmCell) deckNode() {
	p.t.Helper()
	var err error
	p.deckID, err = p.edge.DB.CreateProcessNode(processes.NodeInput{ProcessID: p.processID, CoreNodeName: ksrDeck,
		Code: "KSR9", Name: ksrDeck, Sequence: 9, Enabled: true})
	mustNil(p.t, err, "the paired position's process node")
	_, err = p.edge.DB.EnsureProcessNodeRuntime(p.deckID)
	mustNil(p.t, err, "the paired position's runtime")
	mustNil(p.t, edgemessaging.NewPlantClaimsPublisher(p.edge.DB, "edge.test", 0).PublishChanged(p.processID),
		"publish the plant claims")
	p.bus.PushBins()
	p.settle()
}

// seatGone forces a process node's seat to say its carrier has gone: no bin
// bound, the departure recorded (carrierGone), as a lift leaves it.
func (p *pmCell) seatGone(nodeID int64) {
	p.t.Helper()
	mustNil(p.t, p.edge.DB.SetProcessNodeActiveBinID(nodeID, nil), "the seat holds no bin")
	mustNil(p.t, p.edge.DB.SetProcessNodeRuntimeLinesidePayload(nodeID, "", false, string(domain.CarrierDeparted)),
		"the seat's carrier departed")
}

// pmChangeoverIntoVacant: a changeover into a press whose positions are
// vacant: the line's bin taken off and the paired position empty at Core,
// each seat recording its carrier gone. The outgoing style is the row's mode
// (a press, or across modes any other); the incoming is a press of B. START
// sends each position its own swap, Core leaves out the lift of a bin that is
// not there, and the changeover runs to CUTOVER with a B bin on each.
func pmChangeoverIntoVacant(p *pmCell) {
	p.deckNode()
	p.takeLineBinOff()
	p.bus.PushBins()
	p.settle()
	p.seatGone(p.nodeID)
	p.seatGone(p.deckID)

	label := "START into a vacant press"
	before := p.lastID()
	if _, err := p.edge.Engine.StartProcessChangeover(p.processID, p.styleB, "ksr", ""); err != nil {
		p.dump(label)
		p.t.Fatalf("%s refused: %v", label, err)
	}
	p.tick()
	m := p.read(before)
	want := p.legsWant() + 1 // the line's swap, and the drop at the paired position the incoming style adds
	if p.press() {
		want = 2 // each position its own leg
	}
	if len(m.legs) != want || len(m.other) != 0 {
		p.dump(label)
		p.t.Fatalf("%s: legs %d, other %d; want %d legs and no other order", label, len(m.legs), len(m.other), want)
	}
	p.runChangeover(label, before, ksrLine, ksrDeck)
	p.settled("the end")
}

// pmUnchanged: style B claims the press exactly as A does (sameB), and the
// paired position is vacant. START plans the press Unchanged and makes no
// order at it. The press runs the same part under both styles, so a tap while
// the changeover is armed is taken (the request guard refuses by position:
// guardStyleTransition, changesNothingAt) and behaves as case 1 on A's claim,
// which leaves the next carrier on the paired position; CUTOVER; then one tap,
// on B's claim, swaps that carrier onto the line.
func pmUnchanged(p *pmCell) {
	label := "START, the press Unchanged"
	before := p.lastID()
	if _, err := p.edge.Engine.StartProcessChangeover(p.processID, p.styleB, "ksr", ""); err != nil {
		p.dump(label)
		p.t.Fatalf("%s refused: %v", label, err)
	}
	p.tick()
	if made := p.newRows(before); len(made) != 0 {
		p.dump(label)
		p.t.Fatalf("%s: %d orders made, want none: the press's claim does not change", label, len(made))
	}
	co, err := p.edge.DB.GetActiveProcessChangeover(p.processID)
	mustNil(p.t, err, "the active changeover")
	tasks, err := p.edge.DB.ListChangeoverNodeTasks(co.ID)
	mustNil(p.t, err, "the changeover's node tasks")
	situation := ""
	for _, task := range tasks {
		if task.ProcessNodeID == p.nodeID {
			situation = task.Situation
		}
	}
	if situation != string(edgeengine.SituationUnchanged) {
		p.t.Errorf("%s: the line's task is %q, want %q", label, situation, edgeengine.SituationUnchanged)
	}

	p.vacantDeckSwap("one tap with the changeover armed, the press unchanged")

	p.runChangeover(label, before)
	claimB, err := p.edge.DB.GetStyleNodeClaimByNode(p.styleB, ksrLine)
	mustNil(p.t, err, "B's claim at the line")
	mustNil(p.t, p.edge.DB.SetProcessNodeRuntime(p.nodeID, &claimB.ID, 30), "B's claim, parts counted")
	p.settle()
	after := "one tap after CUTOVER, on B's claim, a carrier on the paired position"
	p.swap(after, func() { p.mustTap(after) })
	p.lineBinOut(after)
	p.settled("the end")
}
