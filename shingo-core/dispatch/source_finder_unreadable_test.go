package dispatch

import (
	"errors"
	"reflect"
	"testing"

	"shingo/protocol"
	"shingocore/store/bins"
)

// A search that did not run is not an answer, at every call site in the
// cascade. A finder call site that reads `err != nil || bin == nil` as one
// condition turns a query that throws into "none found", and the ask parks on
// a plausible cause, indistinguishable from the search working. "The plant is
// out of material" and "Core could not ask" have opposite remedies, so the
// unreadable search is a cause of its own, read on the queue-cause histogram.
// Wait, never fail: a read that did not answer is not a fact about the plant,
// so the order holds and the scanner's retry is the releaser.

// TestUnreadableSearch_ParksRatherThanAnswering drives a real error through
// each tier that runs a finder, and requires the SAME disposition every time.
//
// Scar: a finder query naming a CTE that did not exist threw on every call;
// every caller read `err != nil || bin == nil` as "no empty found", and the
// whole gate came back clean while the plant read as out of material.
func TestUnreadableSearch_ParksRatherThanAnswering(t *testing.T) {
	t.Parallel()
	boom := errors.New("relation \"descendants\" does not exist")

	cases := []struct {
		name  string
		build func() (*SourceFinder, SourceNeed)
		// the cause the SAME shape produces when the search runs and matches
		// nothing — the thing the unreadable cause must not be confused with.
		noneFoundCause QueueCause
	}{
		{
			name: "tier 3 — group-scoped empty",
			build: func() (*SourceFinder, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinGroup(110, "UNR-GRP"))
				db.addNode(pinNode(111, "UNR-DEST"))
				db.searchErr = boom
				return NewSourceFinder(db, nil, nil), SourceNeed{
					SourceNode: "UNR-GRP", DeliveryNode: "UNR-DEST",
					PayloadCode: "PANEL-A", Intent: IntentEmpty,
				}
			},
			noneFoundCause: CauseFinderGroupEmpty,
		},
		{
			// Tier 4 once discarded its error (`candidates, _ :=`), stating that the
			// outcome does not depend on whether the read worked.
			name: "tier 4 — node-local candidates",
			build: func() (*SourceFinder, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinNode(115, "UNR-SLOT"))
				db.addNode(pinNode(116, "UNR-ELSEWHERE"))
				db.nodeBinsErr = boom
				return NewSourceFinder(db, nil, nil), SourceNeed{
					SourceNode: "UNR-SLOT", DeliveryNode: "UNR-ELSEWHERE",
					PayloadCode: "PANEL-A", Intent: IntentFull, NodeLocal: true,
				}
			},
			noneFoundCause: CauseFinderNodeEmpty,
		},
		{
			name: "tier 5 — plant-wide full retrieve",
			build: func() (*SourceFinder, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinNode(121, "UNR-LINE"))
				db.searchErr = boom
				return NewSourceFinder(db, nil, nil), SourceNeed{
					DeliveryNode: "UNR-LINE", PayloadCode: "PANEL-A", Intent: IntentFull,
				}
			},
			noneFoundCause: CauseFinderPlantEmpty,
		},
		{
			name: "tier 5 — plant-wide empty, untyped",
			build: func() (*SourceFinder, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinNode(131, "UNR-LINE2"))
				db.searchErr = boom
				return NewSourceFinder(db, nil, nil), SourceNeed{
					DeliveryNode: "UNR-LINE2", PayloadCode: "PANEL-A", Intent: IntentEmpty,
				}
			},
			noneFoundCause: CauseFinderPlantEmpty,
		},
		{
			name: "tier 5 — plant-wide empty, typed by a kanban origin",
			build: func() (*SourceFinder, SourceNeed) {
				db := newFakeFinderDB()
				db.addNode(pinNode(141, "UNR-LINE3"))
				db.addNode(pinGroup(142, "UNR-KEEPER-GRP"))
				db.kanbanType["11111111-2222-3333-4444-555555555555"] = "UNR-45x58"
				db.kanban["11111111-2222-3333-4444-555555555555"] = "UNR-KEEPER-GRP"
				db.searchErr = boom
				return NewSourceFinder(db, nil, nil), SourceNeed{
					DeliveryNode: "UNR-LINE3", Intent: IntentEmpty,
					OriginID: "11111111-2222-3333-4444-555555555555",
				}
			},
			noneFoundCause: CauseFinderNoEmptyOfType,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, need := tc.build()
			got := f.FindSourceForNeed(need)

			if got.Outcome != OutcomeWait {
				t.Fatalf("Outcome = %v, want Wait. A read that did not answer is not a fact "+
					"about the plant — terminalising here kills orders on a database blip",
					got.Outcome)
			}
			if got.QueueCause == tc.noneFoundCause {
				t.Errorf("QueueCause = %q — the SAME cause a successful search producing "+
					"nothing would give. That is the collapse: an outage reads as a shortage, "+
					"and the histogram cannot tell them apart", got.QueueCause)
			}
			if got.QueueCause != CauseFinderSourceUnreadable {
				t.Errorf("QueueCause = %q, want %q", got.QueueCause, CauseFinderSourceUnreadable)
			}
			if got.QueueCode != protocol.QueueWaitingForMaterial {
				t.Errorf("QueueCode = %q, want %q", got.QueueCode, protocol.QueueWaitingForMaterial)
			}
		})
	}
}

// And sql.ErrNoRows still means none-found: an audit that made every empty
// result unreadable would report every dry group as a Core outage. The fakes
// in this package return sql.ErrNoRows, as the store does.
func TestNoneFoundIsStillNoneFound(t *testing.T) {
	t.Parallel()
	db := newFakeFinderDB()
	db.addNode(pinGroup(150, "NF-GRP"))
	db.addNode(pinNode(151, "NF-DEST"))
	// No searchErr: the finders return sql.ErrNoRows, exactly as the store does.

	f := NewSourceFinder(db, nil, nil)
	got := f.FindSourceForNeed(SourceNeed{
		SourceNode: "NF-GRP", DeliveryNode: "NF-DEST",
		PayloadCode: "PANEL-A", Intent: IntentEmpty,
	})

	if got.QueueCause != CauseFinderGroupEmpty {
		t.Errorf("QueueCause = %q, want %q. sql.ErrNoRows is the store's spelling of "+
			"'the query ran and matched nothing' — reading it as a failure would report "+
			"every dry group in the plant as an outage", got.QueueCause, CauseFinderGroupEmpty)
	}
}

// A found bin is still a found bin — the audit adds an arm, it does not gate
// the happy path behind a new condition.
func TestUnreadableAudit_LeavesTheFoundPathAlone(t *testing.T) {
	t.Parallel()
	db := newFakeFinderDB()
	at := int64(161)
	db.addNode(pinNode(160, "OK-DEST"))
	db.addNode(pinNode(at, "OK-SLOT"))
	db.globalEmpty = &bins.Bin{ID: 1600, Label: "OK-BIN", NodeID: &at}

	f := NewSourceFinder(db, nil, nil)
	got := f.FindSourceForNeed(SourceNeed{
		DeliveryNode: "OK-DEST", PayloadCode: "PANEL-A", Intent: IntentEmpty,
	})
	if got.Outcome != OutcomeFound || got.Bin == nil || got.Bin.ID != 1600 {
		t.Fatalf("outcome=%v bin=%v, want Found with bin 1600", got.Outcome, got.Bin)
	}
}

// ── the fence reaches the query, with both rules on it ──────────────────────

// The finder builds the fence from the need and hands it down; the rules are
// tested at the query (store/bins/fence_test.go), and this asserts the wire:
// the two inputs travel unaltered from the order to the search, so a finder
// that dropped the argument fails here.
func TestEmptyFence_ReachesThePlantWideSearch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		need SourceNeed
		want bins.EmptyFence
	}{
		{
			name: "an ask that names no press is an outsider at every strict kanban",
			need: SourceNeed{DeliveryNode: "FN-DEST", PayloadCode: "PANEL-A", Intent: IntentEmpty},
			want: bins.EmptyFence{Asking: true},
		},
		{
			name: "a press carries its process node — rule (i)'s input",
			need: SourceNeed{DeliveryNode: "FN-DEST", PayloadCode: "PANEL-A", Intent: IntentEmpty,
				ProcessNode: "FN-PRESS-1"},
			want: bins.EmptyFence{ProcessNode: "FN-PRESS-1", Asking: true},
		},
		{
			name: "a keeper top-off carries its own group — rule (ii)'s input",
			need: SourceNeed{DeliveryNode: "FN-DEST", Intent: IntentEmpty,
				OriginID: "11111111-2222-3333-4444-555555555555"},
			want: bins.EmptyFence{OriginGroup: "FN-KEEPER-GRP", Asking: true},
		},
		{
			name: "both, when both are known",
			need: SourceNeed{DeliveryNode: "FN-DEST", Intent: IntentEmpty,
				ProcessNode: "FN-PRESS-1", OriginID: "11111111-2222-3333-4444-555555555555"},
			want: bins.EmptyFence{ProcessNode: "FN-PRESS-1", OriginGroup: "FN-KEEPER-GRP", Asking: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := newFakeFinderDB()
			db.addNode(pinNode(200, "FN-DEST"))
			db.kanbanType["11111111-2222-3333-4444-555555555555"] = "FN-45x58"
			db.kanban["11111111-2222-3333-4444-555555555555"] = "FN-KEEPER-GRP"

			NewSourceFinder(db, nil, nil).FindSourceForNeed(tc.need)

			if !reflect.DeepEqual(db.lastFence, tc.want) {
				t.Errorf("fence handed to the search = %+v, want %+v", db.lastFence, tc.want)
			}
		})
	}
}

// A read failure fences nothing rather than everything: an unreadable episode
// costs one carrier from a fenced group, corrected next tick, where "fence
// everything" would park every empty pull in the plant at once.
func TestEmptyFence_ReadFailureDoesNotFenceEverything(t *testing.T) {
	t.Parallel()
	db := newFakeFinderDB()
	db.addNode(pinNode(210, "FN-ERR-DEST"))
	db.kanbanTypeErr = errors.New("episode read failed")

	NewSourceFinder(db, nil, nil).FindSourceForNeed(SourceNeed{
		DeliveryNode: "FN-ERR-DEST", PayloadCode: "PANEL-A", Intent: IntentEmpty,
		ProcessNode: "FN-PRESS-9", OriginID: "11111111-2222-3333-4444-555555555555",
	})

	// The process half still travels — it did not come from the failed read.
	if db.lastFence.OriginGroup != "" {
		t.Errorf("OriginGroup = %q after a failed episode read, want blank — a guess about "+
			"which group an ask is filling is worse than no fence", db.lastFence.OriginGroup)
	}
	if db.lastFence.ProcessNode != "FN-PRESS-9" {
		t.Errorf("ProcessNode = %q, want it carried through. It comes off the order, not "+
			"out of the read that failed", db.lastFence.ProcessNode)
	}
}
