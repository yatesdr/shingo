package plan

import (
	"testing"

	"shingo/protocol"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// vacated_test.go — ClearAtStep, the one answer to "will this node be clear when
// the set-down reaches it", over a fake slot book.

// clearReader is the reads ClearAtStep makes: nodes by name and id, the bins on
// a node, an order's reservations. Every other Reader method is the nil
// embedded interface, so a credit reaching one panics the test.
type clearReader struct {
	Reader
	byName   map[string]*nodes.Node
	byID     map[int64]*nodes.Node
	onNode   map[int64][]*bins.Bin
	reserved map[int64][]int64
}

func (r *clearReader) GetNodeByDotName(name string) (*nodes.Node, error) { return r.byName[name], nil }
func (r *clearReader) GetNode(id int64) (*nodes.Node, error)             { return r.byID[id], nil }
func (r *clearReader) ListBinsByNode(id int64) ([]*bins.Bin, error)      { return r.onNode[id], nil }
func (r *clearReader) BinsReservedByOrder(id int64) ([]int64, error)     { return r.reserved[id], nil }

func (r *clearReader) node(id int64, name string, parent *nodes.Node) *nodes.Node {
	n := &nodes.Node{ID: id, Name: name, Enabled: true}
	if parent != nil {
		n.ParentID = &parent.ID
	}
	r.byName[name], r.byID[id] = n, n
	return n
}

const (
	clearLeg     = 100 // the leg asking: the return
	clearSibling = 200 // its swap sibling: the supply
	clearBin     = 7
)

func clearStep(action, node string) Step {
	s := Step{Action: action, Node: node}
	if action == protocol.ActionWait {
		s.WaitKind = protocol.WaitKindStation
	}
	return s
}

// TestClearAtStep_TheOneCredit asks the one credit of every shape its rule
// names (docs/order-lifecycle.md, "A drop onto the slot a committed lift
// vacates"): a return (wait LINE, lift LINE, set down on HOME) asks whether
// HOME will be clear, with its sibling's plan.
func TestClearAtStep_TheOneCredit(t *testing.T) {
	t.Parallel()
	ret := []Step{clearStep(protocol.ActionWait, "LINE"), clearStep(protocol.ActionPickup, "LINE"),
		clearStep(protocol.ActionDropoff, "HOME")}
	noWait := []Step{clearStep(protocol.ActionPickup, "LINE"), clearStep(protocol.ActionDropoff, "HOME")}
	sentSupply := []Step{clearStep(protocol.ActionPickup, "HOME"), clearStep(protocol.ActionDropoff, "STAGE"),
		clearStep(protocol.ActionWait, "STAGE"), clearStep(protocol.ActionPickup, "STAGE"),
		clearStep(protocol.ActionDropoff, "LINE")}
	standingSupply := []Step{clearStep(protocol.ActionWait, "HOME"), clearStep(protocol.ActionPickup, "HOME"),
		clearStep(protocol.ActionDropoff, "LINE")}

	type world struct {
		bins     []*bins.Bin // on HOME
		grouped  string      // HOME's parent type: "" none, "LANE", or "NGRP" (a plain group)
		reserved []int64     // the leg's own reservations
	}
	free := func() *bins.Bin { return &bins.Bin{ID: clearBin} }
	heldBy := func(o int64) *bins.Bin { return &bins.Bin{ID: clearBin, ClaimedBy: &o} }
	pendingFor := func(o int64) *bins.Bin {
		return &bins.Bin{ID: clearBin, HasPendingReservation: true, PendingReservedBy: &o}
	}
	lift := func(step int) []Lift { return []Lift{{Bin: clearBin, Node: "HOME", Step: step}} }

	for _, c := range []struct {
		name     string
		w        world
		steps    []Step
		sib      *PairLeg // the sibling
		inPass   bool     // handed over by the pass (else read from the store)
		synth    bool     // HOME is synthetic
		want     CreditBy
		held     bool
		release  bool
		grants   bool // Grants: the askers that re-point or pass a gate take it
		stamped  bool // StampOf writes a stamp on a named (not fungible) drop
		ownFung  bool // StampOf writes the own stamp on a fungible drop
		stampPrt bool // ... and it names the partner
	}{
		{name: "nothing on the home", steps: ret, want: CreditEmpty},
		{name: "the leg's own earlier lift takes the only bin", w: world{bins: []*bins.Bin{heldBy(clearLeg)}},
			steps: []Step{clearStep(protocol.ActionPickup, "HOME"), clearStep(protocol.ActionDropoff, "LINE"),
				clearStep(protocol.ActionPickup, "LINE"), clearStep(protocol.ActionDropoff, "HOME")},
			want: CreditOwn, grants: true, ownFung: true},
		{name: "b1: the sibling's lift is sent at dispatch, in the pass", w: world{bins: []*bins.Bin{pendingFor(clearSibling)}},
			steps: ret, sib: &PairLeg{Partner: clearSibling, Steps: sentSupply, Lifts: lift(0)}, inPass: true,
			want: CreditSent, held: true, release: true, grants: true, stamped: true, stampPrt: true},
		{name: "b1 from the store: stamped too (the owner's ruling Q1), granted to the spot alone", w: world{bins: []*bins.Bin{heldBy(clearSibling)}},
			steps: ret, sib: &PairLeg{Partner: clearSibling, Steps: sentSupply},
			want: CreditSent, held: true, release: true, stamped: true, stampPrt: true},
		{name: "b1 with no station wait before the set-down: Core could not hold it, no grant",
			w: world{bins: []*bins.Bin{pendingFor(clearSibling)}}, steps: noWait,
			sib: &PairLeg{Partner: clearSibling, Steps: sentSupply, Lifts: lift(0)}, inPass: true,
			want: CreditSent, held: true},
		{name: "b1 on a bin nobody holds yet", w: world{bins: []*bins.Bin{free()}},
			steps: ret, sib: &PairLeg{Partner: clearSibling, Steps: sentSupply},
			want: CreditSent, release: true},
		{name: "b1 in the pass on a bin it did not claim at that lift", w: world{bins: []*bins.Bin{pendingFor(clearSibling)}},
			steps: ret, sib: &PairLeg{Partner: clearSibling, Steps: sentSupply}, inPass: true, want: CreditNone},
		{name: "b2: the sibling waits standing on the home, then lifts", w: world{bins: []*bins.Bin{free()}},
			steps: ret, sib: &PairLeg{Partner: clearSibling, Steps: standingSupply},
			want: CreditStanding, release: true},
		{name: "b2 in the pass: never stamped", w: world{bins: []*bins.Bin{pendingFor(clearSibling)}},
			steps: ret, sib: &PairLeg{Partner: clearSibling, Steps: standingSupply, Lifts: lift(1)}, inPass: true,
			want: CreditStanding, held: true, release: true},
		// Two shapes the one credit does not credit.
		{name: "the set-back-down: the sibling lifts, sets back down on the home and lifts again",
			w: world{bins: []*bins.Bin{pendingFor(clearSibling)}}, steps: ret,
			sib: &PairLeg{Partner: clearSibling, Steps: []Step{clearStep(protocol.ActionPickup, "HOME"),
				clearStep(protocol.ActionDropoff, "HOME"), clearStep(protocol.ActionWait, "HOME"),
				clearStep(protocol.ActionPickup, "HOME"), clearStep(protocol.ActionDropoff, "LINE")}, Lifts: lift(0)},
			inPass: true, want: CreditNone},
		{name: "a lift after a wait at some other node", w: world{bins: []*bins.Bin{free()}}, steps: ret,
			sib: &PairLeg{Partner: clearSibling, Steps: []Step{clearStep(protocol.ActionWait, "STAGE"),
				clearStep(protocol.ActionPickup, "HOME"), clearStep(protocol.ActionDropoff, "LINE")}},
			want: CreditNone},
		{name: "the sibling sets down on the home after its lift", w: world{bins: []*bins.Bin{free()}}, steps: ret,
			sib: &PairLeg{Partner: clearSibling, Steps: []Step{clearStep(protocol.ActionPickup, "HOME"),
				clearStep(protocol.ActionDropoff, "HOME")}},
			want: CreditNone},
		{name: "the sibling lifts elsewhere", w: world{bins: []*bins.Bin{free()}}, steps: ret,
			sib: &PairLeg{Partner: clearSibling, Steps: []Step{clearStep(protocol.ActionPickup, "STAGE"),
				clearStep(protocol.ActionDropoff, "LINE")}},
			want: CreditNone},
		{name: "another order holds the bin", w: world{bins: []*bins.Bin{heldBy(999)}}, steps: ret,
			sib: &PairLeg{Partner: clearSibling, Steps: sentSupply}, want: CreditNone},
		{name: "another order has the bin reserved", w: world{bins: []*bins.Bin{pendingFor(999)}}, steps: ret,
			sib: &PairLeg{Partner: clearSibling, Steps: sentSupply}, want: CreditNone},
		{name: "no live sibling", w: world{bins: []*bins.Bin{free()}}, steps: ret, want: CreditNone},
		{name: "two bins: one lift empties one", w: world{bins: []*bins.Bin{free(), {ID: 8}}}, steps: ret,
			sib: &PairLeg{Partner: clearSibling, Steps: sentSupply}, want: CreditNone},
		{name: "a lane slot is never clear by a sibling", w: world{bins: []*bins.Bin{free()}, grouped: protocol.NodeClassLANE},
			steps: ret, sib: &PairLeg{Partner: clearSibling, Steps: sentSupply}, want: CreditNone},
		{name: "a lane slot is not clear even when empty", w: world{grouped: protocol.NodeClassLANE}, steps: ret, want: CreditNone},
		{name: "a group child is asked like any node", w: world{bins: []*bins.Bin{free()}, grouped: protocol.NodeClassNGRP},
			steps: ret, sib: &PairLeg{Partner: clearSibling, Steps: standingSupply}, want: CreditStanding, release: true},
		{name: "a synthetic node is never clear", synth: true, steps: ret, want: CreditNone},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := &clearReader{byName: map[string]*nodes.Node{}, byID: map[int64]*nodes.Node{},
				onNode: map[int64][]*bins.Bin{}, reserved: map[int64][]int64{clearLeg: c.w.reserved}}
			var parent *nodes.Node
			if c.w.grouped != "" {
				parent = r.node(9, "PARENT", nil)
				parent.NodeTypeCode = c.w.grouped
			}
			home := r.node(1, "HOME", parent)
			home.IsSynthetic = c.synth
			r.node(2, "LINE", nil)
			r.node(3, "STAGE", nil)
			for _, b := range c.w.bins {
				b.NodeID = &home.ID
			}
			r.onNode[home.ID] = c.w.bins
			var sib *Sibling
			if c.sib != nil {
				if c.inPass {
					sib = NewSibling(c.sib, nil)
				} else {
					sib = NewSibling(nil, func() *PairLeg { return c.sib })
				}
			}
			p := NewPlanner(r, nil, nil, nil)
			f := len(c.steps) - 1
			got := p.ClearAtStep(Need{Order: clearLeg, Sibling: sib}, c.steps, f, "HOME")
			if got.By != c.want || got.Clear != (c.want != CreditNone) {
				t.Fatalf("credit %+v, want By %d (clear %v)", got, c.want, c.want != CreditNone)
			}
			if c.want == CreditSent || c.want == CreditStanding {
				if got.Partner != clearSibling || got.Bin != clearBin || got.Held != c.held || got.Release != c.release ||
					got.InPass != (c.inPass && c.want == CreditSent) {
					t.Errorf("credit %+v: want partner %d, bin %d, held %v, release %v, in pass %v", got,
						clearSibling, clearBin, c.held, c.release, c.inPass)
				}
			}
			if got.Grants() != c.grants {
				t.Errorf("Grants() = %v, want %v", got.Grants(), c.grants)
			}
			if st := StampOf("HOME", true, got); (st != nil) != (c.stamped || c.ownFung) {
				t.Errorf("StampOf on a fungible drop = %+v, want stamped %v", st, c.stamped || c.ownFung)
			}
			st := StampOf("HOME", false, got)
			if (st != nil) != c.stamped {
				t.Fatalf("StampOf = %+v, want stamped %v", st, c.stamped)
			}
			if st != nil && (st.Node != "HOME" || st.Bin != clearBin || (st.Partner != 0) != c.stampPrt) {
				t.Errorf("stamp %+v: want node HOME, bin %d, partner named %v", st, clearBin, c.stampPrt)
			}
		})
	}
}
