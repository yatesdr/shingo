package dispatch

import (
	"errors"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The source cascade's observable contract: which finder was consulted, the
// outcome, and the queue cause, per tier. Without these, a strict arm that
// widened a scope, or a fragment consolidation that swapped one tier's cause
// for its neighbour's, would land green.

// ── The tier → cause golden matrix ──────────────────────────────────────────

// pinNode is the least node that satisfies the cascade's lookups.
func pinNode(id int64, name string) *nodes.Node {
	return &nodes.Node{ID: id, Name: name, Enabled: true}
}

func pinGroup(id int64, name string) *nodes.Node {
	return &nodes.Node{ID: id, Name: name, Enabled: true, IsSynthetic: true,
		NodeTypeCode: protocol.NodeClassNGRP}
}

// TestPin_TierToCauseMatrix asserts, per tier, the exact triple a dry need
// produces, and that no neighbouring finder was consulted on the way. The
// negative call counts matter: a tier that queued for the right reason after
// also running the plant-wide scan looks identical in an outcome assertion and
// is a different program.
func TestPin_TierToCauseMatrix(t *testing.T) {
	t.Parallel()

	type calls struct{ fifo, globalEmpty, groupEmpty, typedGroup, typedGlobal int }

	cases := []struct {
		name string
		// build returns a finder and the need to run through it.
		build func(t *testing.T) (*SourceFinder, *fakeFinderDB, SourceNeed)
		// what the cascade must answer.
		outcome Outcome
		code    protocol.QueueCode
		cause   QueueCause
		// and which finders must have been consulted. Every field is asserted,
		// so a NEW call on any of them fails here.
		want calls
	}{
		{
			name: "tier 1 — NGRP source, resolver has no material",
			build: func(t *testing.T) (*SourceFinder, *fakeFinderDB, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinGroup(10, "PIN-GRP"))
				db.addNode(pinNode(11, "PIN-DEST"))
				r := &pinResolver{err: errors.New("no available slot in node group PIN-GRP")}
				return NewSourceFinder(db, r, nil), db, SourceNeed{
					SourceNode: "PIN-GRP", DeliveryNode: "PIN-DEST",
					PayloadCode: "PANEL-A", Intent: IntentFull,
				}
			},
			outcome: OutcomeWait, code: protocol.QueueWaitingForMaterial,
			cause: CauseFinderGroupEmpty,
			// Tier 1 is terminal on a capacity error: it does not fall through to the
			// plant-wide FIFO.
			want: calls{},
		},
		{
			name: "tier 3 — group-scoped empty, untyped, group dry",
			build: func(t *testing.T) (*SourceFinder, *fakeFinderDB, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinGroup(20, "PIN-MKT"))
				db.addNode(pinNode(21, "PIN-LINE"))
				return NewSourceFinder(db, nil, nil), db, SourceNeed{
					SourceNode: "PIN-MKT", DeliveryNode: "PIN-LINE",
					PayloadCode: "PANEL-A", Intent: IntentEmpty,
				}
			},
			outcome: OutcomeWait, code: protocol.QueueWaitingForMaterial,
			cause: CauseFinderGroupEmpty,
			// Scoped, not widened: the tier refuses to fall through (a wrong-supermarket
			// pull at Hopkinsville). groupEmpty is 1: it asked its own group and stopped.
			want: calls{groupEmpty: 1},
		},
		{
			name: "tier 4 — node-local move, nothing parked at the node",
			build: func(t *testing.T) (*SourceFinder, *fakeFinderDB, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinNode(30, "PIN-SLOT"))
				db.addNode(pinNode(31, "PIN-ELSEWHERE"))
				return NewSourceFinder(db, nil, nil), db, SourceNeed{
					SourceNode: "PIN-SLOT", DeliveryNode: "PIN-ELSEWHERE",
					PayloadCode: "PANEL-A", Intent: IntentFull, NodeLocal: true,
				}
			},
			outcome: OutcomeWait, code: protocol.QueueWaitingForMaterial,
			cause: CauseFinderNodeEmpty,
			// A move never widens: tier 5 gates on !moveShaped, and this zero is the
			// whole node-local widening class.
			want: calls{},
		},
		{
			// The case the !moveShaped gate guards: a move-shaped need naming no source
			// threads past every earlier tier (tier 1 needs a synthetic node, tiers 2 and
			// 4 a resolved source node) and reaches tier 5 with only the gate before a
			// plant-wide scan. The tier-4 case below returns Wait before tier 5.
			name: "tier 5 gate — move-shaped, no source named, never widens",
			build: func(t *testing.T) (*SourceFinder, *fakeFinderDB, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinNode(35, "PIN-MOVE-DEST"))
				db.fifoBin = &bins.Bin{ID: 350, Label: "PIN-TEMPTING-BIN"}
				return NewSourceFinder(db, nil, nil), db, SourceNeed{
					DeliveryNode: "PIN-MOVE-DEST",
					Intent:       IntentFull, NodeLocal: true,
				}
			},
			outcome: OutcomeWait, code: protocol.QueueWaitingForMaterial,
			cause: CauseFinderPlantEmpty,
			want:  calls{},
		},
		{
			name: "tier 5 — plant-wide full retrieve, nothing anywhere",
			build: func(t *testing.T) (*SourceFinder, *fakeFinderDB, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinNode(41, "PIN-LINE5"))
				return NewSourceFinder(db, nil, nil), db, SourceNeed{
					DeliveryNode: "PIN-LINE5", PayloadCode: "PANEL-A", Intent: IntentFull,
				}
			},
			outcome: OutcomeWait, code: protocol.QueueWaitingForMaterial,
			cause: CauseFinderPlantEmpty,
			want:  calls{fifo: 1},
		},
		{
			name: "tier 5 — plant-wide empty, untyped, nothing anywhere",
			build: func(t *testing.T) (*SourceFinder, *fakeFinderDB, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinNode(51, "PIN-LINE6"))
				return NewSourceFinder(db, nil, nil), db, SourceNeed{
					DeliveryNode: "PIN-LINE6", PayloadCode: "PANEL-A", Intent: IntentEmpty,
				}
			},
			outcome: OutcomeWait, code: protocol.QueueWaitingForMaterial,
			cause: CauseFinderPlantEmpty,
			want:  calls{globalEmpty: 1},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, db, need := tc.build(t)
			got := f.FindSourceForNeed(need)

			if got.Outcome != tc.outcome {
				t.Errorf("Outcome = %v, want %v", got.Outcome, tc.outcome)
			}
			if got.QueueCode != tc.code {
				t.Errorf("QueueCode = %q, want %q", got.QueueCode, tc.code)
			}
			if got.QueueCause != tc.cause {
				t.Errorf("QueueCause = %q, want %q. The cause IS the operator deliverable — "+
					"it is what a histogram separates and what the releaser keys on — so a "+
					"tier that produces its neighbour's cause has changed behaviour even if "+
					"the outcome is identical", got.QueueCause, tc.cause)
			}
			gotCalls := calls{db.fifoCalls, db.globalEmptyCalls, db.groupEmptyCalls,
				db.typedGroupCalls, db.typedGlobalCalls}
			if gotCalls != tc.want {
				t.Errorf("finder calls = %+v, want %+v. A non-zero where zero was expected is "+
					"a FALL-THROUGH, which is the bug class this cascade's shape exists to "+
					"prevent; a zero where one was expected means the tier stopped being "+
					"reached at all", gotCalls, tc.want)
			}
		})
	}
}

// pinResolver is the least NodeResolver the tier-1 arm needs.
type pinResolver struct {
	err error
	res *binresolver.ResolveResult
}

func (r *pinResolver) Resolve(_ *nodes.Node, _ binresolver.ResolveMode, _ string,
	_ binresolver.BinTypeStatement, _ reservations.DigAsker, _ binresolver.BinFilter) (*binresolver.ResolveResult, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.res, nil
}

// ── honored, not approximated, at the tier ───────────────────────────────────

// A declared type is searched for, and its absence waits scoped: the type is
// in the WHERE of the query the tier calls, not a rejection after the fact,
// where one wrong-typed carrier at the mouth would mask every right-typed one
// behind it (CauseFinderNoEmptyOfType).
func TestPin_TypedGroupNeedWaitsScopedRatherThanWidening(t *testing.T) {
	t.Parallel()
	db := newFakeFinderDB()
	db.addNode(pinGroup(60, "PIN-TYPED-GRP"))
	db.addNode(pinNode(61, "PIN-TYPED-DEST"))

	// The type the need wants is absent; another type is present in the group,
	// and the wanted type is available plant-wide. Both are traps.
	db.typedEmpty["PIN-OTHER"] = &bins.Bin{ID: 900, Label: "WRONG-TYPE"}
	db.globalEmpty = &bins.Bin{ID: 901, Label: "RIGHT-TYPE-PLANT-WIDE"}

	// A kanban origin pins the type — the one wire that makes a need typed.
	db.kanbanType["11111111-2222-3333-4444-555555555555"] = "PIN-WANTED"
	db.kanban["11111111-2222-3333-4444-555555555555"] = "PIN-TYPED-GRP"

	f := NewSourceFinder(db, nil, nil)
	got := f.FindSourceForNeed(SourceNeed{
		SourceNode: "PIN-TYPED-GRP", DeliveryNode: "PIN-TYPED-DEST",
		Intent: IntentEmpty, OriginID: "11111111-2222-3333-4444-555555555555",
	})

	if got.Outcome != OutcomeWait {
		t.Fatalf("Outcome = %v, want Wait — a declared type that is absent WAITS", got.Outcome)
	}
	if got.QueueCause != CauseFinderNoEmptyOfType {
		t.Errorf("QueueCause = %q, want %q. 'The group has empties, none of the type' is a "+
			"different operator situation from 'the group is empty', and the two must not "+
			"collapse", got.QueueCause, CauseFinderNoEmptyOfType)
	}
	if db.typedGroupCalls != 1 {
		t.Errorf("typedGroupCalls = %d, want 1 — the TYPED group finder is the one a typed "+
			"need must reach", db.typedGroupCalls)
	}
	if db.groupEmptyCalls != 0 {
		t.Errorf("groupEmptyCalls = %d, want 0 — the untyped group finder would have taken "+
			"the wrong-typed carrier", db.groupEmptyCalls)
	}
	if db.globalEmptyCalls != 0 || db.typedGlobalCalls != 0 {
		t.Errorf("plant-wide calls = %d untyped / %d typed, want 0/0. A group-scoped need "+
			"that widens is the Hopkinsville wrong-supermarket pull",
			db.globalEmptyCalls, db.typedGlobalCalls)
	}
}

// ── Replay determinism ──────────────────────────────────────────────────────

// Unchanged state, the same answer, twice: the cascade holds no memory between
// runs, so the scanner re-runs selection rather than re-picking around what it
// tried, and the dig-blind loop below depends on that.
func TestPin_ReplayIsDeterministic(t *testing.T) {
	t.Parallel()
	db := newFakeFinderDB()
	db.addNode(pinNode(71, "PIN-DET-DEST"))
	// The carrier stands at a real node: tier 6 reads the slot back to decide
	// whether the pick is buried, so a node-less bin would fail there for a
	// reason that has nothing to do with determinism.
	at := int64(72)
	db.addNode(pinNode(at, "PIN-DET-SLOT"))
	db.globalEmpty = &bins.Bin{ID: 700, Label: "PIN-DET-BIN", NodeID: &at}

	f := NewSourceFinder(db, nil, nil)
	need := SourceNeed{DeliveryNode: "PIN-DET-DEST", PayloadCode: "PANEL-A", Intent: IntentEmpty}

	first := f.FindSourceForNeed(need)
	second := f.FindSourceForNeed(need)

	if first.Outcome != OutcomeFound || second.Outcome != OutcomeFound {
		t.Fatalf("outcomes = %v / %v, want Found both times", first.Outcome, second.Outcome)
	}
	if first.Bin == nil || second.Bin == nil || first.Bin.ID != second.Bin.ID {
		t.Fatalf("bins = %v / %v — unchanged state must select the same carrier. A cascade "+
			"that rotated would mask the source-lock loop as a retry that eventually wins",
			first.Bin, second.Bin)
	}
}

// ── the Asker ─────────────────────────────────────────────────────────────────

// SourceNeed.Asker is filled on the simple path: the empty tiers read it, and
// an unfilled asker would exclude a compound parent from its own dig, unable
// to see the carrier the dig uncovered for it.
func TestAskerIsFilledOnTheSimplePath(t *testing.T) {
	t.Parallel()
	db := newFakeFinderDB()
	db.addNode(pinNode(90, "ASK-DEST"))
	db.globalEmpty = nil

	order := &orders.Order{ID: 4242, DeliveryNode: "ASK-DEST", PayloadCode: "PANEL-A"}
	NewSourceFinder(db, nil, nil).FindSource(order, IntentEmpty)

	want := reservations.AskerFor(4242, 4242)
	if db.lastAsker != want {
		t.Errorf("asker handed to the search = %+v, want %+v. An order with no compound "+
			"parent owns lane locks on its own behalf", db.lastAsker, want)
	}
}

// And a compound child asks on its parent's behalf: a child that asked only
// as itself would be shut out of the lane its own compound holds.
func TestAskerCarriesTheLaneOwnerForACompoundChild(t *testing.T) {
	t.Parallel()
	db := newFakeFinderDB()
	db.addNode(pinNode(91, "ASK-DEST-2"))

	parent := int64(7000)
	order := &orders.Order{ID: 7001, ParentOrderID: &parent,
		DeliveryNode: "ASK-DEST-2", PayloadCode: "PANEL-A"}
	NewSourceFinder(db, nil, nil).FindSource(order, IntentEmpty)

	want := reservations.AskerFor(7001, 7000)
	if db.lastAsker != want {
		t.Errorf("asker = %+v, want %+v — a child works inside a lane its parent locked",
			db.lastAsker, want)
	}
}
