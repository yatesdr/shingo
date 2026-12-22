package engine

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// operator_window_pullback_test.go — the pull-back picker (site 12 of the
// reads) and its source check (site 13) decide from the bins table: the
// market's members are its group row's, each slot's bin is its member row,
// and a table that may not be decided from refuses with its sentence. No HTTP
// read: the Core client points nowhere. The move's naming of the bin and its
// auto-clear have their tests in order_intent_restart_test.go.

// pullbackTable is a produce loader window PB-WIN whose outbound market
// PB-MARKET has two slots, and the engine to pull from it.
func pullbackTable(t *testing.T) (*Engine, int64) {
	t.Helper()
	db := testEngineDB(t)
	nodeID := seedIntentNode(t, db, "PB-PROC", "PB-WIN")
	eng := newIntentEngine(t, db)
	coreNeverAnswers(t, eng)
	eng.SetCoreLoaders([]protocol.LoaderInfo{pullbackLoader("PB-WIN")})
	return eng, nodeID
}

func TestPullFromMarket_DecidesFromTheTable(t *testing.T) {
	t.Parallel()
	eng, nodeID := pullbackTable(t)
	holdActableBins(t, eng,
		protocol.NodeBinsRow{Node: "PB-MARKET", State: protocol.BinsStateGroup, Members: []string{"PB-MKT-1", "PB-MKT-2"}},
		protocol.NodeBinsRow{Node: "PB-MKT-1", BinID: 88, Occupied: true, PayloadCode: "PB-PART", Stocked: true,
			Partial: true, UOPCapacity: 48},
		protocol.NodeBinsRow{Node: "PB-MKT-2"})

	// The picker lists the slot holding a labelled bin, with what its row
	// carries: stocked and partial, no count.
	bins, err := eng.FetchMarketBins(nodeID)
	testutil.MustNoErr(t, err, "FetchMarketBins")
	if len(bins) != 1 || bins[0].NodeName != "PB-MKT-1" || bins[0].PayloadCode != "PB-PART" ||
		!bins[0].Stocked || !bins[0].Partial || bins[0].UOPCapacity != 48 {
		t.Errorf("picker = %+v, want PB-MKT-1 carrying PB-PART, stocked, partial, capacity 48", bins)
	}

	// An empty slot: refused, nothing pulled.
	err = eng.PullFromMarket(nodeID, "PB-MKT-2")
	if err == nil || !strings.Contains(err.Error(), "no bin at market slot PB-MKT-2") {
		t.Errorf("pull from an empty slot: err = %v, want the no-bin refusal", err)
	}
	if moves := emptyOutMoves(t, eng, "PB-MKT-2"); len(moves) != 0 {
		t.Errorf("an empty slot's pull created moves: %+v", moves)
	}

	// A table that may not be decided from: both refuse with the sentence.
	eng.feeds.now = func() time.Time { return time.Now().Add(ActableAckWithin + time.Second) }
	if _, err := eng.FetchMarketBins(nodeID); err == nil ||
		err.Error() != "Core has not answered for PB-MKT-1, nothing was done" {
		t.Errorf("picker, not actable: err = %v, want the no-answer sentence", err)
	}
	err = eng.PullFromMarket(nodeID, "PB-MKT-1")
	if err == nil || err.Error() != "Core has not answered for PB-MKT-1, nothing was done" {
		t.Errorf("pull, not actable: err = %v, want the no-answer sentence", err)
	}
	if moves := emptyOutMoves(t, eng, "PB-MKT-1"); len(moves) != 0 {
		t.Errorf("a pull from a table not actable created moves: %+v", moves)
	}
}

// TestPullFromMarket_AnUnknownMarketIsNotAnEmptyOne: the picker lists no bins
// only for a market whose slots Core has named and whose rows may be decided
// from. With no row for the market, or a table gone old, the picker and the
// pull say Core has not answered; a market Core says is no group is named as
// having no slots.
func TestPullFromMarket_AnUnknownMarketIsNotAnEmptyOne(t *testing.T) {
	t.Parallel()
	const unanswered = "Core has not answered for PB-MARKET, nothing was done"
	group := func(members ...string) protocol.NodeBinsRow {
		return protocol.NodeBinsRow{Node: "PB-MARKET", State: protocol.BinsStateGroup, Members: members}
	}
	for _, c := range []struct {
		name string
		rows []protocol.NodeBinsRow
		old  bool
		want string // the refusal, "" for a list
	}{
		{"no table held", nil, false, unanswered},
		{"no row for the market", []protocol.NodeBinsRow{{Node: "PB-WIN"}}, false, unanswered},
		{"a market with no slots, the table old", []protocol.NodeBinsRow{group()}, true, "Core has not answered, nothing was done"},
		{"a market that is one spot", []protocol.NodeBinsRow{{Node: "PB-MARKET", State: protocol.BinsStateEmpty}}, false,
			"PB-MARKET has no slots at Core, so there is no bin to pull back from it"},
		{"a market with no slots", []protocol.NodeBinsRow{group()}, false, ""},
		{"a market whose slots are empty", []protocol.NodeBinsRow{group("PB-MKT-1"), {Node: "PB-MKT-1"}}, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, nodeID := pullbackTable(t)
			if c.rows != nil {
				holdActableBins(t, eng, c.rows...)
			}
			if c.old {
				eng.feeds.now = func() time.Time { return time.Now().Add(ActableAckWithin + time.Second) }
			}
			bins, err := eng.FetchMarketBins(nodeID)
			if c.want == "" {
				if err != nil || len(bins) != 0 {
					t.Errorf("the picker = %+v, %v, want an empty list", bins, err)
				}
				return
			}
			if err == nil || err.Error() != c.want {
				t.Errorf("the picker: %+v, %v, want %q", bins, err, c.want)
			}
			if c.old {
				return // no slot to name: its pull is refused as not in the market
			}
			if err := eng.PullFromMarket(nodeID, "PB-MKT-1"); err == nil || err.Error() != c.want {
				t.Errorf("the pull: %v, want %q", err, c.want)
			}
		})
	}
}
