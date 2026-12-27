package engine

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// log_correction_test.go: the Edge's receipt of Core's corrections
// (HandleLogCorrection, stationlog.TakeCorrection). The seats are
// fenceFixture's: bin 4401 bound at generation 3.

// correctedSeat is a seat holding bin 4401 open at count, at core node node.
func correctedSeat(t *testing.T, node string, count int) (*Engine, int64, int64) {
	t.Helper()
	eng, nodeID, _, binID := fenceFixture(t, node)
	_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached = ? WHERE process_node_id = ?`,
		count, nodeID)
	testutil.MustNoErr(t, err, "the seat's count")
	return eng, nodeID, binID
}

// ownDraw is a stroke the Edge counted at seat, charging its cart parts as a
// consume seat does: the seat's count less parts, and its draw row. It returns
// the row.
func ownDraw(t *testing.T, eng *Engine, seat int64, node string, parts int) stationlog.Ref {
	t.Helper()
	_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached = remaining_uop_cached - ?
		WHERE process_node_id = ?`, parts, seat)
	testutil.MustNoErr(t, err, "the stroke's count")
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: parts, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true}
	ref, err := stationlog.AppendDraw(eng.db.DB, stationlog.Draw{Seat: seat, Node: node, Rule: protocol.CountRuleVersion,
		In: in, Out: protocol.StrokeOutcome{Kind: protocol.StrokeCharged, Charge: parts}})
	testutil.MustNoErr(t, err, "the stroke's draw row")
	return ref
}

// countAsOf is Core's count correction id: cart's count n as of row r, at node.
func countAsOf(id int64, node string, cart int64, n int, r stationlog.Ref) *protocol.LogCorrection {
	return &protocol.LogCorrection{ID: id, Kind: protocol.LogCorrectionCount, Node: node, Cart: cart, Count: &n,
		AsOfEra: r.Era, AsOf: r.ID}
}

// correctionRows is the log's correction rows, "core id|outcome|seat|parts".
func correctionRows(t *testing.T, eng *Engine) []string {
	t.Helper()
	rows, err := eng.db.Query(`SELECT json_extract(body, '$.core') || '|' || json_extract(body, '$.outcome') || '|' ||
		json_extract(body, '$.seat') || '|' || COALESCE(json_extract(body, '$.parts'), 0)
		FROM station_log WHERE kind = 'correction' ORDER BY era, id`)
	testutil.MustNoErr(t, err, "read the correction rows")
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		testutil.MustNoErr(t, rows.Scan(&s), "a correction row")
		out = append(out, s)
	}
	testutil.MustNoErr(t, rows.Err(), "the correction rows")
	return out
}

// TestLogCorrection_ACountReappliesTheSeatsRowsAfterItsRow (CS16): cart B,
// counted 30, is at the seat, and the Edge charges it one part on each of four
// strokes (rows R1-R4), so it holds 26. Core, which holds two of them its
// own way, says 29 as of R2, then 28 as of R4 (the correction sent, then a new
// one). Taking 29 as of R2 sets 29 less R3's and R4's parts, 27; taking 28 as
// of R4 then sets 28, Core's count. Taking only 28 as of R4 (the correction
// moved in place before it was sent) sets 28 too.
func TestLogCorrection_ACountReappliesTheSeatsRowsAfterItsRow(t *testing.T) {
	t.Parallel()
	for _, sent := range []bool{true, false} {
		node := fmt.Sprintf("COR-CS16-%t", sent)
		eng, seat, b := correctedSeat(t, node, 30)
		var r [5]stationlog.Ref
		for i := 1; i <= 4; i++ {
			r[i] = ownDraw(t, eng, seat, node, 1)
		}
		if got := runtimeCount(t, eng, seat); got != 26 {
			t.Fatalf("sent %t: the seat holds %d after its four strokes, want 26", sent, got)
		}
		if sent {
			eng.HandleLogCorrection(wire, countAsOf(1, node, b, 29, r[2]))
			if got := runtimeCount(t, eng, seat); got != 27 {
				t.Errorf("sent %t: 29 as of R2 sets %d, want 27: 29 less the two strokes after R2", sent, got)
			}
		}
		eng.HandleLogCorrection(wire, countAsOf(2, node, b, 28, r[4]))
		if got := runtimeCount(t, eng, seat); got != 28 {
			t.Errorf("sent %t: then 28 as of R4 sets %d, want Core's 28", sent, got)
		}
		want := []string{fmt.Sprintf("2|applied|%d|0", seat)}
		if sent {
			want = append([]string{fmt.Sprintf("1|applied|%d|-2", seat)}, want...)
		}
		if got := correctionRows(t, eng); !reflect.DeepEqual(got, want) {
			t.Errorf("sent %t: the correction rows are %q, want %q", sent, got, want)
		}
	}
}

// TestLogCorrection_ACopyWritesNothing: a count correction taken, then a
// stroke, then the same correction again (a copy on the wire, or one sent
// again after a restart): the copy writes no row and leaves the count where the
// stroke left it. A seat correction's copy writes no row either. Core's
// correction moved in place before it was sent (the same id, as of the same
// row, another count) is not a copy: it is taken.
func TestLogCorrection_ACopyWritesNothing(t *testing.T) {
	t.Parallel()
	const node = "COR-COPY"
	eng, seat, b := correctedSeat(t, node, 30)
	r := ownDraw(t, eng, seat, node, 1)
	c := countAsOf(7, node, b, 25, r)
	eng.HandleLogCorrection(wire, c)
	ownDraw(t, eng, seat, node, 1)
	eng.HandleLogCorrection(wire, c)
	if got := runtimeCount(t, eng, seat); got != 24 {
		t.Errorf("the copy after a stroke: the seat holds %d, want 24: 25, less the stroke, untouched by the copy", got)
	}
	sc := &protocol.LogCorrection{ID: 8, Kind: protocol.LogCorrectionSeat, Seat: seat, Node: node, Cart: b, SeatCart: b,
		AsOfEra: r.Era, AsOf: r.ID}
	eng.HandleLogCorrection(wire, sc)
	eng.HandleLogCorrection(wire, sc)
	want := []string{fmt.Sprintf("7|applied|%d|0", seat), fmt.Sprintf("8|agrees|%d|0", seat)}
	if got := correctionRows(t, eng); !reflect.DeepEqual(got, want) {
		t.Errorf("after each correction and its copy: the correction rows are %q, want %q", got, want)
	}
	eng.HandleLogCorrection(wire, countAsOf(7, node, b, 20, r))
	if got := runtimeCount(t, eng, seat); got != 19 {
		t.Errorf("Core's correction 7 moved to 20 as of the same row: the seat holds %d, want 19: 20 less the stroke after", got)
	}
}

// TestLogCorrection_NeverLiftsAStop: a stopped seat with a hold of 4 takes a
// count correction: its count is set, and it is still stopped with its hold of
// 4, and no stop's or hold's row is written. (A person's count lifts a stop:
// writeEndingHold.)
func TestLogCorrection_NeverLiftsAStop(t *testing.T) {
	t.Parallel()
	const node = "COR-STOP"
	eng, seat, b := correctedSeat(t, node, 30)
	r := ownDraw(t, eng, seat, node, 1)
	_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET hold_stopped = 1, pending_uop_delta = 4,
		pending_uop_payload = 'PART-A' WHERE process_node_id = ?`, seat)
	testutil.MustNoErr(t, err, "stop the seat")
	eng.HandleLogCorrection(wire, countAsOf(1, node, b, 12, r))
	rt := runtimeOf(t, eng, seat)
	if rt.RemainingUOPCached != 12 || !rt.HoldStopped || rt.PendingUOPDelta != 4 {
		t.Errorf("the stopped seat after the correction: count %d, stopped %t, hold %d; want 12, stopped, 4",
			rt.RemainingUOPCached, rt.HoldStopped, rt.PendingUOPDelta)
	}
	var n int
	testutil.MustNoErr(t, eng.db.QueryRow(`SELECT COUNT(*) FROM station_log WHERE kind IN ('stop_lifted', 'hold_cleared',
		'hold_dropped', 'hold_carried')`).Scan(&n), "count the stop and hold rows")
	if n != 0 {
		t.Errorf("the correction wrote %d stop or hold rows, want none", n)
	}
}

// TestLogCorrection_TwoLiveSeatsOnTheNodeSetNothing (design M8): where a
// second process of the station has a live seat on the node, a count
// correction and a seat correction set nothing and ask nothing: each is a
// two_seats row. Once that process is deleted, the node's one live seat takes
// the next.
func TestLogCorrection_TwoLiveSeatsOnTheNodeSetNothing(t *testing.T) {
	t.Parallel()
	const node = "COR-TWO"
	eng, seat, b := correctedSeat(t, node, 30)
	eng.setAskKinds([]string{protocol.AskSeatRepair})
	other, err := eng.db.CreateProcess("COR-TWO-OTHER", "", "", "", false)
	testutil.MustNoErr(t, err, "the other process")
	_, err = eng.db.CreateProcessNode(processes.NodeInput{ProcessID: other, CoreNodeName: node, Code: "CT2",
		Name: "the other seat", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "the other process's seat")
	r := ownDraw(t, eng, seat, node, 1)
	eng.HandleLogCorrection(wire, countAsOf(1, node, b, 10, r))
	eng.HandleLogCorrection(wire, &protocol.LogCorrection{ID: 2, Kind: protocol.LogCorrectionSeat, Seat: seat, Node: node,
		SeatCart: b, AsOfEra: r.Era, AsOf: r.ID})
	if got := runtimeCount(t, eng, seat); got != 29 {
		t.Errorf("two live seats: the seat holds %d, want its own 29", got)
	}
	if asked := answerSeatRepairs(t, eng, func(string) *protocol.BinLanded { return nil }, false); len(asked) != 0 {
		t.Errorf("two live seats: the seat correction asked %d seat repairs, want none", len(asked))
	}
	_, err = eng.db.Exec(`UPDATE processes SET deleted_at = datetime('now') WHERE id = ?`, other)
	testutil.MustNoErr(t, err, "delete the other process")
	eng.HandleLogCorrection(wire, countAsOf(3, node, b, 10, r))
	if got := runtimeCount(t, eng, seat); got != 10 {
		t.Errorf("one live seat again: the seat holds %d, want Core's 10", got)
	}
	want := []string{"1|two_seats|0|0", "2|two_seats|0|0", fmt.Sprintf("3|applied|%d|0", seat)}
	if got := correctionRows(t, eng); !reflect.DeepEqual(got, want) {
		t.Errorf("the correction rows are %q, want %q", got, want)
	}
}

// TestLogCorrection_AnOlderCountThanTheSeatTookSinceSetsNothing: a count the
// seat took for its cart after a correction's row (Core's count, a count row)
// supersedes the correction: it sets nothing. So does one the Edge applied as
// of a later row: a late correction as of an earlier row, taken after it,
// sets nothing. A cart not open at the seat takes none.
func TestLogCorrection_AnOlderCountThanTheSeatTookSinceSetsNothing(t *testing.T) {
	t.Parallel()
	const node = "COR-OLDER"
	eng, seat, b := correctedSeat(t, node, 30)
	r1 := ownDraw(t, eng, seat, node, 1)
	_, err := processes.SetCountFromCore(eng.db.DB, processes.CoreCount{Seat: processes.CarrierOf(runtimeOf(t, eng, seat)),
		Bin: b, Epoch: 3, Count: 20, By: protocol.ActorCoreLifecycle})
	testutil.MustNoErr(t, err, "Core's count after row 1")
	eng.HandleLogCorrection(wire, countAsOf(1, node, b, 15, r1))
	if got := runtimeCount(t, eng, seat); got != 20 {
		t.Errorf("a correction as of a row before Core's count: the seat holds %d, want the count's 20", got)
	}
	r2 := ownDraw(t, eng, seat, node, 1)
	r3 := ownDraw(t, eng, seat, node, 1)
	eng.HandleLogCorrection(wire, countAsOf(2, node, b, 16, r3))
	eng.HandleLogCorrection(wire, countAsOf(3, node, b, 12, r2))
	if got := runtimeCount(t, eng, seat); got != 16 {
		t.Errorf("a late correction as of R2 after one as of R3: the seat holds %d, want R3's 16", got)
	}
	eng.HandleLogCorrection(wire, countAsOf(4, node, b+1, 9, r3))
	want := []string{fmt.Sprintf("1|superseded|%d|0", seat), fmt.Sprintf("2|applied|%d|0", seat),
		fmt.Sprintf("3|superseded|%d|0", seat), fmt.Sprintf("4|not_at_seat|%d|0", seat)}
	if got := correctionRows(t, eng); !reflect.DeepEqual(got, want) {
		t.Errorf("the correction rows are %q, want %q", got, want)
	}
}

// TestLogCorrection_ASeatCorrectionAsksTheSeatRepair: a seat holding cart A
// takes Core's seat correction that no cart is there: it sets nothing itself
// and asks the seat repair at once, naming A, and Core's answer of no cart
// clears the seat. A seat correction the seat agrees with asks nothing, nor
// does one while Core does not answer the seat repair.
func TestLogCorrection_ASeatCorrectionAsksTheSeatRepair(t *testing.T) {
	t.Parallel()
	none := func(string) *protocol.BinLanded { return nil }
	for _, c := range []struct {
		name  string
		kinds []string
		cart  int64 // Core's cart; 0 for none, -1 for the seat's own
		asked int
	}{
		{"none there", []string{protocol.AskSeatRepair}, 0, 1},
		{"the seat's own cart", []string{protocol.AskSeatRepair}, -1, 0},
		{"a Core that does not answer the seat repair", []string{protocol.AskReseat}, 0, 0},
	} {
		const node = "COR-SEAT"
		eng, seat, a := correctedSeat(t, node, 30)
		eng.askAppliers = askAppliersByKind() // the fixture's engine is built bare; New sets them
		eng.setAskKinds(c.kinds)
		r := ownDraw(t, eng, seat, node, 1)
		cart := c.cart
		if cart < 0 {
			cart = a
		}
		eng.HandleLogCorrection(wire, &protocol.LogCorrection{ID: 1, Kind: protocol.LogCorrectionSeat, Seat: seat,
			Node: node, Cart: cart, SeatCart: a, AsOfEra: r.Era, AsOf: r.ID})
		if got := cartOf(runtimeOf(t, eng, seat).ActiveBinID); got != a {
			t.Errorf("%s: the correction itself left the seat holding %d, want A (%d): it sets nothing", c.name, got, a)
		}
		asked := answerSeatRepairs(t, eng, none, false)
		if len(asked) != c.asked {
			t.Errorf("%s: %d seat repairs asked, want %d", c.name, len(asked), c.asked)
			continue
		}
		if c.asked == 1 {
			if asked[0].Saw.BinID != a {
				t.Errorf("%s: the ask saw bin %d, want A (%d)", c.name, asked[0].Saw.BinID, a)
			}
			if got := runtimeOf(t, eng, seat).ActiveBinID; got != nil {
				t.Errorf("%s: after Core's answer of no cart the seat holds %d, want none", c.name, *got)
			}
		}
	}
}

// TestLogCorrection_WaitsForTheCountLock: a correction is a seat writer and
// waits for countMu, as TestSeatWriters_TakeTheCountLock's writers do: started
// while the test holds the lock, it has not set the count until the lock is
// let go, and has after.
func TestLogCorrection_WaitsForTheCountLock(t *testing.T) {
	t.Parallel()
	const node = "COR-LOCK"
	eng, seat, b := correctedSeat(t, node, 25)
	r := ownDraw(t, eng, seat, node, 1)
	eng.countMu.Lock()
	done := make(chan struct{})
	go func() { eng.HandleLogCorrection(wire, countAsOf(1, node, b, 7, r)); close(done) }()
	select {
	case <-done:
		eng.countMu.Unlock()
		t.Fatal("the correction was taken while countMu was held")
	case <-time.After(200 * time.Millisecond):
	}
	if got := runtimeCount(t, eng, seat); got != 24 {
		t.Errorf("the seat reads %d while the lock is held, want its own 24", got)
	}
	eng.countMu.Unlock()
	<-done
	if got := runtimeCount(t, eng, seat); got != 7 {
		t.Errorf("the seat reads %d after the lock was let go, want Core's 7", got)
	}
}
