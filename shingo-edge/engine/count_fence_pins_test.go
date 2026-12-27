package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	"shingoedge/uop"
)

// How the Edge takes a count Core states. One naming a row of this station's
// log is applied at that row, rebased by the seat's rows after it
// (countAtRow); any other is written as Core stated it. The record-count
// fence that rebased a count on the station's delta stream went with the
// stream (CS41): an older Core's fence (AsOfNet, AsOfSeq) is read only to
// tell its announcement from a current Core's.

// fenceFixture binds bin 4401 at epoch 3 on a fresh node and wires the real
// accumulator (never started, so only an explicit Flush sends). Returns the
// engine, the node id, the accumulator and the bin id.
func fenceFixture(t *testing.T, coreNode string) (*Engine, int64, *uop.Mutator, int64) {
	t.Helper()
	eng := newCoverageEngine(t)
	nodeID, binID := boundNodeFixture(t, eng, coreNode, 4401, 3)
	acc := uop.New(eng.db, eng.cfg.StationID(), eng.db, eng.db)
	eng.SetInventoryDeltaSink(acc)
	return eng, nodeID, acc, binID
}

func runtimeCount(t *testing.T, eng *Engine, nodeID int64) int {
	t.Helper()
	rt, err := eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	return rt.RemainingUOPCached
}

func i64(v int64) *int64 { return &v }

// stoppedStream is the station's stream for bin at epoch 3 as the upgrade
// stopped it: next seq seq, net net (inventory_delta_seq, the scope the
// cutover row carries).
func stoppedStream(t *testing.T, eng *Engine, binID, seq, net int64) {
	t.Helper()
	_, err := eng.db.Exec(`INSERT INTO inventory_delta_seq (scope_kind, scope_key, epoch, next_seq, net)
		VALUES (?, ?, 3, ?, ?)`, protocol.InvDeltaScopeBin, strconv.FormatInt(binID, 10), seq, net)
	testutil.MustNoErr(t, err, "the stopped stream")
}

// fenced builds the adjustment Core sends for a count of n taken when it had
// applied this station's stream up to (seq, net).
func fenced(eng *Engine, binID int64, node string, n int, net, seq int64) protocol.UOPAdjustment {
	return protocol.UOPAdjustment{
		BinID: binID, CoreNodeName: node, NewRemaining: n, Epoch: 3, Actor: "operator-under-test",
		AsOfNet: i64(net), AsOfSeq: i64(seq), AsOfStation: eng.cfg.StationID(),
	}
}

// TestFence_OldCoreKeepsTheAbsoluteWrite: no AsOfNet (a Core built before the
// fence, or a count with no anchored cursor) is today's behaviour.
func TestFence_OldCoreKeepsTheAbsoluteWrite(t *testing.T) {
	t.Parallel()
	eng, nodeID, _, binID := fenceFixture(t, "FENCE-OLD")
	stoppedStream(t, eng, binID, 2, -10)

	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID: binID, CoreNodeName: "FENCE-OLD", NewRemaining: 50, Epoch: 3, Actor: "operator-under-test",
	})
	if got := runtimeCount(t, eng, nodeID); got != 50 {
		t.Errorf("Edge count = %d, want 50 (no fence: absolute write)", got)
	}
}

// TestFence_EmptySlotGuardStillHolds: lane T's guard is not weakened. A fenced
// correction for a carrier that has left an empty slot at an older stamp does
// not rebind it.
func TestFence_EmptySlotGuardStillHolds(t *testing.T) {
	t.Parallel()
	eng, nodeID, _, binID := fenceFixture(t, "FENCE-EMPTY")
	rt, err := eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	b := binID
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, rt.ActiveClaimID, &b, 5, 25), "move to 5")
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBin(nodeID, rt.ActiveClaimID, nil, 0), "empty the slot")

	eng.HandleUOPAdjustment(fenced(eng, binID, "FENCE-EMPTY", 50, 0, 1)) // epoch 3 < 5

	after, err := eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if after.ActiveBinID != nil {
		t.Errorf("active bin = %v, want nil: a departed carrier's older stamp must not rebind", *after.ActiveBinID)
	}
}

// TestCount_ACountWithNoRowIsWrittenAsStated: a count Core states naming no
// row of this station's log is written as stated, whatever stream fence it
// carries, as Core wrote it (CS41: the count fence goes at log stations; the
// rows carry the counts). The stream stopped at the upgrade at net -15 and the
// fence says Core had applied -10: the seat reads 50, where the fence rebased
// it to 45. Core's announcement fenced at an older seq, delivered after, lands
// too. The line's count Core took as stated (its reply fenced: no row Core
// counts the station from its log at) also drops the seat's held pile, as a
// person's count does.
func TestCount_ACountWithNoRowIsWrittenAsStated(t *testing.T) {
	t.Parallel()
	t.Run("Core's announcement", func(t *testing.T) {
		t.Parallel()
		eng, nodeID, _, binID := fenceFixture(t, "FENCE-AS-STATED")
		stoppedStream(t, eng, binID, 3, -15)
		eng.HandleUOPAdjustment(fenced(eng, binID, "FENCE-AS-STATED", 50, -10, 5))
		if got := runtimeCount(t, eng, nodeID); got != 50 {
			t.Errorf("after a count fenced at net -10 the seat reads %d, want 50: as Core stated it", got)
		}
		eng.HandleUOPAdjustment(fenced(eng, binID, "FENCE-AS-STATED", 60, -10, 3))
		if got := runtimeCount(t, eng, nodeID); got != 60 {
			t.Errorf("after a count fenced at an older seq the seat reads %d, want 60: as Core stated it", got)
		}
	})
	t.Run("the line's count, Core's reply fenced", func(t *testing.T) {
		t.Parallel()
		eng, nodeID, _, binID := fenceFixture(t, "FENCE-LINE-STATED")
		stoppedStream(t, eng, binID, 3, -15)
		_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET pending_uop_delta = 7, pending_uop_payload = 'PART-A'
			WHERE process_node_id = ?`, nodeID)
		testutil.MustNoErr(t, err, "a held pile of 7")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "bin_id": binID, "expected": 15,
				"uop_remaining": 50, "delta_epoch": 3, "as_of_net": -10, "as_of_seq": 1, "as_of_station": eng.cfg.StationID()})
		}))
		defer srv.Close()
		bridgeCore(t, eng, srv.URL)
		testutil.MustNoErr(t, eng.RecordBinCount(nodeID, drawn(eng, nodeID), 50, "line-operator"), "RecordBinCount")
		rt := runtimeOf(t, eng, nodeID)
		if rt.RemainingUOPCached != 50 || rt.PendingUOPDelta != 0 {
			t.Errorf("after the line's count Core took as stated the seat reads %d with a pile of %d, want 50 and "+
				"none: as Core stated it, the person's count dropping the pile", rt.RemainingUOPCached, rt.PendingUOPDelta)
		}
	})
}

// TestLineCount_TheCountIsRebasedByTheDrawsAfterItsRow: the line count is asked
// at the station log's head; Core declares the person's 50 at that row
// (RecordCountAtLogRow), and states it to the station with no stream fence in
// its reply and in its announcement, which names the row. k strokes of 1 part
// drawn while the count is out (k = 0, 1, 5) leave the seat at 50 - k, which
// is Core's 50 with the same k on top (D34). Whichever of the reply and the
// announcement lands second moves nothing; 3 parts drawn after the reply and 1
// after the announcement each count once; a reply never heard leaves the
// announcement to set the seat, at the same row.
func TestLineCount_TheCountIsRebasedByTheDrawsAfterItsRow(t *testing.T) {
	t.Parallel()
	for _, k := range []int{0, 1, 5} {
		for _, order := range []string{"reply first", "announcement first", "reply never heard"} {
			t.Run(fmt.Sprintf("%d strokes, %s", k, order), func(t *testing.T) {
				t.Parallel()
				lineCountAtTheRow(t, k, order)
			})
		}
	}
}

// lineCountAtTheRow is one case of
// TestLineCount_TheCountIsRebasedByTheDrawsAfterItsRow.
func lineCountAtTheRow(t *testing.T, k int, order string) {
	t.Helper()
	eng, nodeID, _, binID := fenceFixture(t, "FENCE-LINE")
	node, err := eng.db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the node")
	stroke := func(parts int) {
		eng.handleConsumeTick(node, runtimeOf(t, eng, nodeID), windowClaim, windowTick(node, parts))
	}
	at, err := stationlog.Head(eng.db.DB)
	testutil.MustNoErr(t, err, "the head the count is asked at")
	announce := func() {
		eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: binID, CoreNodeName: "FENCE-LINE", NewRemaining: 50,
			Epoch: 3, Actor: "line-operator", LogEra: at.Era, LogID: at.ID})
	}
	if order == "reply never heard" {
		coreNeverAnswers(t, eng)
	} else {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for range k {
				stroke(1)
			}
			if order == "announcement first" {
				announce()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "ok", "bin_id": binID, "expected": 15, "uop_remaining": 50, "delta_epoch": 3,
			})
		}))
		defer srv.Close()
		bridgeCore(t, eng, srv.URL)
	}
	err = eng.RecordBinCount(nodeID, drawn(eng, nodeID), 50, "line-operator")
	if order == "reply never heard" {
		if !errors.Is(err, ErrAskPending) {
			t.Fatalf("RecordBinCount = %v, want the ask pending", err)
		}
		for range k {
			stroke(1)
		}
		announce()
	} else {
		testutil.MustNoErr(t, err, "RecordBinCount")
	}
	if got := runtimeCount(t, eng, nodeID); got != 50-k {
		t.Fatalf("after the count = %d, want %d: Core's 50 at the row with the %d drawn since on top", got, 50-k, k)
	}
	stroke(3)
	if order == "reply first" {
		announce()
	}
	if got := runtimeCount(t, eng, nodeID); got != 47-k {
		t.Errorf("after 3 more and both copies = %d, want %d: the second copy moves nothing", got, 47-k)
	}
	stroke(1)
	if got := runtimeCount(t, eng, nodeID); got != 46-k {
		t.Errorf("after 1 more = %d, want %d", got, 46-k)
	}
}

// TestHandleUOPAdjustment_ACountAtItsRowIsRebasedByTheRowsAfterIt: Core
// declares a count it made for the cart at the row of this station's log it
// had applied, and names that row on its announcement (UOPAdjustment.LogID):
// a person's 50 at the bins page in the cart's generation, and a reset to 60
// at the next, by a person and by Core's lifecycle. k strokes of one part
// drawn after the row (k = 0, 1, 5) leave the seat at the count less k, at the
// count's generation; a second copy of the announcement moves nothing, and a
// stroke after counts once. An older Core's announcement names no row and is
// taken as it was: a person's count written as is over the strokes, a
// lifecycle announcement of the generation the seat holds ignored.
func TestHandleUOPAdjustment_ACountAtItsRowIsRebasedByTheRowsAfterIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		actor string
		n     int
		epoch int64
	}{
		{"a person's count", "cycle-counter", 50, 3},
		{"a person's reset", protocol.AuditActorUI, 60, 4},
		{"a lifecycle reset", protocol.ActorCoreLifecycle, 60, 4},
	} {
		for _, k := range []int{0, 1, 5} {
			t.Run(fmt.Sprintf("%s, %d strokes", c.name, k), func(t *testing.T) {
				t.Parallel()
				eng, nodeID, stroke := rowFixture(t, "ROW-ANN")
				stroke(2)
				at, err := stationlog.Head(eng.db.DB)
				testutil.MustNoErr(t, err, "the log's head")
				for range k {
					stroke(1)
				}
				body := fmt.Sprintf(`{"bin_id":4401,"core_node_name":"ROW-ANN","new_remaining":%d,"actor":%q,`+
					`"epoch":%d,"log_era":%d,"log_id":%d}`, c.n, c.actor, c.epoch, at.Era, at.ID)
				var adj protocol.UOPAdjustment
				testutil.MustNoErr(t, json.Unmarshal([]byte(body), &adj), "decode the announcement")
				eng.HandleUOPAdjustment(adj)
				if rt := runtimeOf(t, eng, nodeID); rt.RemainingUOPCached != c.n-k || rt.ActiveBinEpoch != c.epoch {
					t.Fatalf("after the announcement the seat reads %d at %d, want %d at %d: %d at row %d/%d with the "+
						"%d drawn since on top", rt.RemainingUOPCached, rt.ActiveBinEpoch, c.n-k, c.epoch, c.n, at.Era, at.ID, k)
				}
				eng.HandleUOPAdjustment(adj)
				stroke(1)
				if got := runtimeCount(t, eng, nodeID); got != c.n-k-1 {
					t.Errorf("after a second copy and a stroke the seat reads %d, want %d: the copy moves nothing, "+
						"the stroke counts once", got, c.n-k-1)
				}
			})
		}
	}

	t.Run("an older Core's count names no row", func(t *testing.T) {
		t.Parallel()
		eng, nodeID, stroke := rowFixture(t, "ROW-OLD")
		stroke(2)
		stroke(3)
		var adj protocol.UOPAdjustment
		testutil.MustNoErr(t, json.Unmarshal([]byte(`{"bin_id":4401,"core_node_name":"ROW-OLD","new_remaining":50,`+
			`"actor":"cycle-counter","epoch":3}`), &adj), "decode the announcement")
		eng.HandleUOPAdjustment(adj)
		if got := runtimeCount(t, eng, nodeID); got != 50 {
			t.Errorf("the seat reads %d, want 50: a count with no row and no fence is written as is", got)
		}
	})

	t.Run("an older Core's announcement of the generation the seat holds", func(t *testing.T) {
		t.Parallel()
		eng, nodeID, stroke := rowFixture(t, "ROW-ECHO")
		stroke(2)
		before := runtimeCount(t, eng, nodeID)
		var adj protocol.UOPAdjustment
		testutil.MustNoErr(t, json.Unmarshal([]byte(`{"bin_id":4401,"core_node_name":"ROW-ECHO","new_remaining":60,`+
			`"actor":"`+protocol.ActorCoreLifecycle+`","epoch":3}`), &adj), "decode the announcement")
		eng.HandleUOPAdjustment(adj)
		if got := runtimeCount(t, eng, nodeID); got != before {
			t.Errorf("the seat reads %d, want %d kept: a lifecycle announcement of the generation the seat "+
				"holds is news already taken", got, before)
		}
	})
}

// seatPresses are the presses whose answer writes the seat's number: how each is
// made, Core's yes (epoch the load it leaves the bin at), and the numbers Core
// announces for it, one a load.
var seatPresses = []seatPress{
	{"LOAD", "PART-W", false, seatLoad, loadedSixty, []int{60}},
	{"LOAD over a partial", "PART-W", false, seatLoad, loadedSixty, []int{0, 60}},
	{"CLEAR", "", false, pressDoors[1].press, func(bin, epoch int64) any {
		return protocol.BinClearResponse{Status: "ok", BinID: bin, DeltaEpoch: epoch, SentOrder: "u"}
	}, []int{0}},
	{"BIN OFF HOME", "", true, func(e *Engine, id int64) error {
		_, err := e.ClearLoaderHome(id, drawn(e, id))
		return err
	}, func(bin, epoch int64) any {
		return protocol.ClearHomeResponse{Status: "ok", Arm: protocol.ClearArmSpot, BinID: bin, DeltaEpoch: epoch}
	}, []int{0}},
}

// seatPress is one of seatPresses.
type seatPress struct {
	name, part string // part: what the bin holds after it
	home       bool
	press      func(e *Engine, id int64) error
	yes        func(bin, epoch int64) any
	says       []int
}

func seatLoad(e *Engine, id int64) error {
	return e.LoadBin(id, drawn(e, id), "PART-W", declaredUOP(60), scManifest)
}

func loadedSixty(bin, epoch int64) any {
	return protocol.BinLoadResponse{Status: "ok", BinID: bin, DeltaEpoch: epoch, UOPRemaining: 60, SentOrder: "u"}
}

// TestPressCount_TheSeatTakesItAtThePressesRow: a LOAD of 60, a CLEAR and a
// home's clear are pressed at a line's seat that holds the bin, at a Core that takes
// none from the log, and five parts are drawn from it before Core is heard. The seat
// reads the press's number less the five, which is Core's count, whichever of Core's
// announcements and the answer comes first. The same answer to a station started since
// changes nothing. Where
// Core already had two of the five as it wrote the number, the seat reads it less
// the other three. The bin's load, its part and the seat's claim are the press's in
// every order, and the row each press leaves names the row it was pressed at.
func TestPressCount_TheSeatTakesItAtThePressesRow(t *testing.T) {
	t.Parallel()
	for i := range seatPresses {
		for _, had := range []int{0, 2} {
			for at := range len(seatPresses[i].says) + 1 {
				t.Run(fmt.Sprintf("%s, Core had %d, %d announced before the answer", seatPresses[i].name, had, at), func(t *testing.T) {
					t.Parallel()
					pressCountAtItsRow(t, i, had, at)
				})
			}
		}
	}
}

// pressCountAtItsRow is one case of TestPressCount_TheSeatTakesItAtThePressesRow.
func pressCountAtItsRow(t *testing.T, i, had, at int) {
	t.Helper()
	c := seatPresses[i]
	eng, id := seatHolding(t, fmt.Sprintf("PRESS-ROW-%d", i), c.home)
	coreTakesPresses(eng, false)
	node, err := eng.db.GetProcessNode(id)
	testutil.MustNoErr(t, err, "the node")
	part := runtimeOf(t, eng, id).LinesidePayloadCode
	_, claimID := seedManualSwapClaim(t, eng.db, "EARLIER", protocol.ClaimRoleConsume, "PART-W", "")
	testutil.MustNoErr(t, eng.db.SetProcessNodeActiveClaim(id, &claimID), "an earlier claim on the seat")
	stroke := func(n int) {
		claim := &processes.NodeClaim{Role: protocol.ClaimRoleConsume, PayloadCode: string(part)}
		for range n {
			eng.handleConsumeTick(node, runtimeOf(t, eng, id), claim, windowTick(node, 1))
		}
	}
	if err := c.press(eng, id); !errors.Is(err, ErrAskPending) {
		t.Fatalf("pressed = %v, want it waiting", err)
	}
	s := onePressOut(t, eng)
	since := startedSince(t, eng)
	stroke(had)
	row, err := stationlog.Head(eng.db.DB)
	testutil.MustNoErr(t, err, "the row Core had")
	stroke(5 - had)

	epoch := s.Epoch + int64(len(c.says))
	answer := func(e *Engine) { answerPress(t, e, s, protocol.AnswerOK, c.yes(s.BinID, epoch), "") }
	for n, says := range c.says {
		if n == at {
			answer(eng)
		}
		eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: s.BinID, CoreNodeName: node.CoreNodeName, NewRemaining: says,
			Epoch: s.Epoch + int64(n) + 1, Actor: protocol.ActorCoreLifecycle, LogEra: row.Era, LogID: row.ID})
	}
	if at == len(c.says) {
		answer(eng)
	}
	rt, left := runtimeOf(t, eng, id), c.says[len(c.says)-1]-(5-had)
	if rt.RemainingUOPCached != left || rt.ActiveBinEpoch != epoch {
		t.Errorf("the seat reads %d of load %d, want Core's %d of load %d", rt.RemainingUOPCached, rt.ActiveBinEpoch, left, epoch)
	}
	if string(rt.LinesidePayloadCode) != c.part || !rt.LinesidePayloadKnown || rt.LinesideSource != string(domain.CarrierFromOperator) {
		t.Errorf("the seat's bin holds %q (known %t, from %s), want %q, known, from the press", rt.LinesidePayloadCode,
			rt.LinesidePayloadKnown, rt.LinesideSource, c.part)
	}
	if rt.ActiveClaimID != nil {
		t.Errorf("the seat is under claim %d, want none: the press was made under the window's own", *rt.ActiveClaimID)
	}
	stroke(1)
	left = runtimeCount(t, eng, id)
	answer(since)
	if got := runtimeCount(t, eng, id); got != left {
		t.Errorf("the same answer again, after a stroke: the seat reads %d, want %d left alone", got, left)
	}
	for _, named := range rowsPressed(t, eng) {
		if named != fmt.Sprintf("%d/%d", s.row.Era, s.row.ID) {
			t.Errorf("a row the press left names row %s, want %d/%d, where it was pressed", named, s.row.Era, s.row.ID)
		}
	}
}

// seatHolding is a line's seat holding 12 of the bin its tile draws, at a Core
// that takes presses from the log and answers none: a stage 2's window, or a home.
func seatHolding(t *testing.T, window string, home bool) (*Engine, int64) {
	t.Helper()
	if home {
		eng, id := homeAtASilentCore(t, true)
		eng.recordLinesideCarrier(id, "HC-HOME", domain.KnownCarrier("PART-W"), domain.CarrierFromLanding)
		return eng, id
	}
	eng, _, id := pressWindow(t, window, true)
	eng.SetInventoryDeltaSink(uop.New(eng.db, "test.station", eng.db, eng.db))
	bin := int64(77)
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(id, nil, &bin, 5, 12), "the seat's bin")
	eng.recordLinesideCarrier(id, window, domain.KnownCarrier("PART-W"), domain.CarrierFromLanding)
	return eng, id
}

// startedSince is eng's station started again with the presses that wait in its log.
func startedSince(t *testing.T, eng *Engine) *Engine {
	t.Helper()
	again := testEngine(t, eng.db)
	again.SetInventoryDeltaSink(uop.New(eng.db, "test.station", eng.db, eng.db))
	adoptActs(again)
	return again
}

// rowsPressed is the row each of a press's rows names, "era/id", in order.
func rowsPressed(t *testing.T, eng *Engine) (named []string) {
	t.Helper()
	rows, err := eng.db.Query(`SELECT COALESCE(json_extract(body, '$.as_of.era') || '/' || json_extract(body, '$.as_of.id'), 'none')
		FROM station_log WHERE json_extract(body, '$.by') IN (?, ?, ?) ORDER BY era, id`, holdDropByManualLoad, byClear, byHomeClear)
	testutil.MustNoErr(t, err, "the presses' rows")
	defer rows.Close()
	for rows.Next() {
		var r string
		testutil.MustNoErr(t, rows.Scan(&r), "a press's row")
		named = append(named, r)
	}
	testutil.MustNoErr(t, rows.Err(), "the presses' rows")
	return named
}

// TestHandleUOPAdjustment_ACountThatBindsIsAtItsRowToo: a person's count binds the
// bin at an empty seat at the row it names, less what the seat drew from that bin
// since, and its bind row says that row. A LOAD of 60 pressed before the bin was
// bound is then the later count: five parts drawn since the tap leave 55, Core's
// announcement or its answer first.
func TestHandleUOPAdjustment_ACountThatBindsIsAtItsRowToo(t *testing.T) {
	t.Parallel()
	t.Run("the seat drew from the bin since", func(t *testing.T) {
		t.Parallel()
		eng, nodeID, stroke := rowFixture(t, "ROW-BIND")
		at, err := stationlog.Head(eng.db.DB)
		testutil.MustNoErr(t, err, "the row Core had")
		stroke(5)
		left, err := eng.carrierLeftIfBound(nodeID, "ROW-BIND", 4401, 0)
		if err != nil || !left {
			t.Fatalf("fixture: the bin left = %t, %v", left, err)
		}
		eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: 4401, CoreNodeName: "ROW-BIND", NewRemaining: 60, Epoch: 4,
			Actor: protocol.AuditActorUI, LogEra: at.Era, LogID: at.ID})
		if rt := runtimeOf(t, eng, nodeID); rt.ActiveBinID == nil || rt.RemainingUOPCached != 55 || rt.ActiveBinEpoch != 4 {
			t.Errorf("the seat holds %d of load %d (bin %s), want 55 of load 4: 60 less the 5 drawn since its row",
				rt.RemainingUOPCached, rt.ActiveBinEpoch, orderRef(rt.ActiveBinID))
		}
	})
	for _, answerFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("a LOAD waits, answered first %t", answerFirst), func(t *testing.T) {
			t.Parallel()
			eng, _, id := pressWindow(t, "PRESS-BOUND", true) // the bin stands there, and the seat holds none
			eng.SetInventoryDeltaSink(uop.New(eng.db, "test.station", eng.db, eng.db))
			node, err := eng.db.GetProcessNode(id)
			testutil.MustNoErr(t, err, "the node")
			if err := seatLoad(eng, id); !errors.Is(err, ErrAskPending) {
				t.Fatalf("LOAD = %v, want it waiting", err)
			}
			s := onePressOut(t, eng)
			says := func(n int, epoch int64, actor string) {
				eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: s.BinID, CoreNodeName: node.CoreNodeName, NewRemaining: n,
					Epoch: epoch, Actor: actor, LogEra: s.row.Era, LogID: s.row.ID})
			}
			says(28, s.Epoch, "cycle-counter")
			eng.recordLinesideCarrier(id, node.CoreNodeName, domain.KnownCarrier("PART-W"), domain.CarrierFromLanding)
			eng.handleConsumeTick(node, runtimeOf(t, eng, id), &processes.NodeClaim{Role: protocol.ClaimRoleConsume,
				PayloadCode: "PART-W"}, windowTick(node, 5))
			if got := runtimeCount(t, eng, id); got != 23 {
				t.Fatalf("fixture: the bin bound at 28 reads %d after 5 parts, want 23", got)
			}

			if answerFirst {
				answerPress(t, eng, s, protocol.AnswerOK, loadedSixty(s.BinID, s.Epoch+1), "")
			}
			says(60, s.Epoch+1, protocol.ActorCoreLifecycle)
			if !answerFirst {
				if got := runtimeCount(t, eng, id); got != 55 {
					t.Errorf("announced, the seat reads %d, want 55: the LOAD's 60 less the 5 since", got)
				}
				answerPress(t, eng, s, protocol.AnswerOK, loadedSixty(s.BinID, s.Epoch+1), "")
			}
			if rt := runtimeOf(t, eng, id); rt.RemainingUOPCached != 55 || rt.ActiveBinEpoch != s.Epoch+1 {
				t.Errorf("the seat reads %d of load %d, want 55 of load %d", rt.RemainingUOPCached, rt.ActiveBinEpoch, s.Epoch+1)
			}
		})
	}
}

// TestPressCount_ALaterCorrectionStands: Core counted a waiting LOAD's bin again
// from the station's log, five parts after the tap, and its correction came before
// the LOAD's answer. The seat keeps the correction's 55 and takes the load and the
// part from the answer: a correction says neither.
func TestPressCount_ALaterCorrectionStands(t *testing.T) {
	t.Parallel()
	eng, id := seatHolding(t, "PRESS-CORRECTED", false)
	node, err := eng.db.GetProcessNode(id)
	testutil.MustNoErr(t, err, "the node")
	if err := seatLoad(eng, id); !errors.Is(err, ErrAskPending) {
		t.Fatalf("LOAD = %v, want it waiting", err)
	}
	s := onePressOut(t, eng)
	eng.handleConsumeTick(node, runtimeOf(t, eng, id), &processes.NodeClaim{Role: protocol.ClaimRoleConsume,
		PayloadCode: "PART-W"}, windowTick(node, 5))
	row, err := stationlog.Head(eng.db.DB)
	testutil.MustNoErr(t, err, "the row Core counted it at")
	eng.HandleLogCorrection(&protocol.Envelope{}, countAsOf(1, node.CoreNodeName, s.BinID, 55, row))
	if got := runtimeCount(t, eng, id); got != 55 {
		t.Fatalf("fixture: corrected, the seat reads %d, want 55", got)
	}
	eng.recordLinesideCarrier(id, node.CoreNodeName, domain.KnownCarrier(""), domain.CarrierFromLanding)

	answerPress(t, eng, s, protocol.AnswerOK, loadedSixty(s.BinID, s.Epoch+1), "")
	if rt := runtimeOf(t, eng, id); rt.RemainingUOPCached != 55 || rt.ActiveBinEpoch != s.Epoch+1 || rt.LinesidePayloadCode != "PART-W" {
		t.Errorf("answered, the seat reads %d of load %d of %q, want 55 of load %d of PART-W",
			rt.RemainingUOPCached, rt.ActiveBinEpoch, rt.LinesidePayloadCode, s.Epoch+1)
	}
}

// rowFixture is fenceFixture's seat (bin 4401 at epoch 3) with a stroke of
// parts, as a PLC tick charges it.
func rowFixture(t *testing.T, coreNode string) (*Engine, int64, func(parts int)) {
	t.Helper()
	eng, nodeID, _, _ := fenceFixture(t, coreNode)
	node, err := eng.db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the node")
	return eng, nodeID, func(parts int) {
		eng.handleConsumeTick(node, runtimeOf(t, eng, nodeID), windowClaim, windowTick(node, parts))
	}
}

// atSeat is c on its way to nodeID's seat as it stands, under the claim it has.
func atSeat(eng *Engine, nodeID int64, c coreCount) coreCount {
	c.node, c.Seat = &processes.Node{ID: nodeID}, processes.CarrierOf(&processes.RuntimeState{ProcessNodeID: nodeID})
	if node, err := eng.db.GetProcessNode(nodeID); err == nil {
		c.node = node
	}
	if rt, err := eng.db.GetProcessNodeRuntime(nodeID); err == nil {
		c.Seat, c.Claim = processes.CarrierOf(rt), rt.ActiveClaimID
	}
	return c
}

// answered is Core's answer of n for bin at epoch, as a COUNT's lands.
func answered(bin, epoch int64, n int) coreCount {
	return coreCount{CoreCount: processes.CoreCount{Bin: bin, Epoch: epoch, Count: n, Onto: processes.OntoRead}}
}

// TestSeatWriters_TakeTheCountLock: the seat writers wait for countMu. Each is
// started while the test holds the lock; it must not have written the seat
// (its cart or its count) until the lock is let go, and must have written the
// count after.
func TestSeatWriters_TakeTheCountLock(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		write func(eng *Engine, nodeID, binID int64)
	}{
		{"carrierLeftAsSeen", func(eng *Engine, nodeID, _ int64) {
			rt, err := eng.db.GetProcessNodeRuntime(nodeID)
			if err == nil {
				err = eng.carrierLeftAsSeen(nodeID, "LOCK-SEAT", seatSawOf(rt), 0, "reseat")
			}
			_ = err // a failed write reads back as the fixture's 25
		}},
		{"the COUNT's answer", func(eng *Engine, nodeID, binID int64) {
			_, _, err := eng.countAtRow(atSeat(eng, nodeID, answered(binID, 4, 7)))
			_ = err // as carrierLeftAsSeen's: a failed write reads back as the fixture's 25
		}},
		{"the release count", func(eng *Engine, nodeID, binID int64) {
			node, err := eng.db.GetProcessNode(nodeID)
			rt, rerr := eng.db.GetProcessNodeRuntime(nodeID)
			if err != nil || rerr != nil {
				return
			}
			eng.writeReleaseCount(0, node, rt, binID, 7, false, false)
		}},
		{"the release count with no accumulator", func(eng *Engine, nodeID, binID int64) {
			eng.SetInventoryDeltaSink(nil)
			node, err := eng.db.GetProcessNode(nodeID)
			rt, rerr := eng.db.GetProcessNodeRuntime(nodeID)
			if err != nil || rerr != nil {
				return
			}
			eng.writeReleaseCount(0, node, rt, binID, 7, false, false)
		}},
		{"the LOAD's seat", func(eng *Engine, nodeID, binID int64) {
			eng.seatPressed(atSeat(eng, nodeID, loadCount(binID+1, 9, 7)), "PART-LOADED")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, nodeID, _, binID := fenceFixture(t, "LOCK-SEAT")
			cart := func() string { return orderRef(runtimeOf(t, eng, nodeID).ActiveBinID) }
			fixtureCart := cart()
			eng.countMu.Lock()
			done := make(chan struct{})
			go func() { c.write(eng, nodeID, binID); close(done) }()
			select {
			case <-done:
				eng.countMu.Unlock()
				t.Fatalf("%s wrote the seat while countMu was held", c.name)
			case <-time.After(200 * time.Millisecond):
			}
			if got := runtimeCount(t, eng, nodeID); got != 25 {
				t.Errorf("%s: the seat reads %d while the lock is held, want the fixture's 25", c.name, got)
			}
			if got := cart(); got != fixtureCart {
				t.Errorf("%s: the seat holds cart %s while the lock is held, want the fixture's %s", c.name, got, fixtureCart)
			}
			eng.countMu.Unlock()
			<-done
			if got := runtimeCount(t, eng, nodeID); got == 25 {
				t.Errorf("%s: the seat still reads 25 after the lock was let go: nothing was written", c.name)
			}
		})
	}
}

// TestSetSeatCount_LandsOnTheNamedCartOrTheEmptySeatRead: a count Core made
// for the carrier it names (a CLEAR's zero, an unfenced Record Count) lands
// while that carrier is bound, or, when the act read the seat with no cart,
// while it still holds none. The act reads A (bin 4401 at epoch 3) or an empty
// seat; B (bin 4402 at 40) can land, or A leave, before the write.
func TestSetSeatCount_LandsOnTheNamedCartOrTheEmptySeatRead(t *testing.T) {
	t.Parallel()
	const a, b = int64(4401), int64(4402)
	bindB := func(t *testing.T, eng *Engine, nodeID int64) {
		t.Helper()
		testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, binPtr(b), 1, 40), "B lands at 40")
	}
	leave := func(t *testing.T, eng *Engine, nodeID int64) {
		t.Helper()
		testutil.MustNoErr(t, eng.db.ClearProcessNodeActiveBinAndCount(nodeID), "the cart leaves")
	}
	for _, c := range []struct {
		name               string
		beforeRead, change func(t *testing.T, eng *Engine, nodeID int64)
		lands              bool
		wantBin            int64 // 0: none
		wantCount          int
	}{
		{name: "A read, A bound", lands: true, wantBin: a, wantCount: 7},
		{name: "A read, B landed", change: bindB, wantBin: b, wantCount: 40},
		{name: "A read, A left", change: leave},
		{name: "no cart read, none since", beforeRead: leave, lands: true, wantCount: 7},
		{name: "no cart read, B landed", beforeRead: leave, change: bindB, wantBin: b, wantCount: 40},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, nodeID, _, _ := fenceFixture(t, "SEAT-COUNT")
			if c.beforeRead != nil {
				c.beforeRead(t, eng, nodeID)
			}
			read := runtimeOf(t, eng, nodeID)
			if c.change != nil {
				c.change(t, eng, nodeID)
			}
			count := atSeat(eng, nodeID, answered(a, 4, 7))
			count.Seat = processes.CarrierOf(read)
			landed, _, err := eng.countAtRow(count)
			testutil.MustNoErr(t, err, "Core's count")
			rt := runtimeOf(t, eng, nodeID)
			var bin int64
			if rt.ActiveBinID != nil {
				bin = *rt.ActiveBinID
			}
			if landed != c.lands || bin != c.wantBin || rt.RemainingUOPCached != c.wantCount {
				t.Errorf("landed=%t, the seat holds bin %d at %d; want landed=%t, bin %d at %d",
					landed, bin, rt.RemainingUOPCached, c.lands, c.wantBin, c.wantCount)
			}
		})
	}
}

// TestReleaseCount_GoesOnlyToTheCartThePressRead: a release's count is
// written only onto the cart the press read at the seat, including none, and
// only while the seat still holds it as read. The press reads A (bin 4401 at
// epoch 3, count 25), B (bin 4402 at epoch 1, count 40) or an empty seat; B
// can land, or A be restamped, between the read and the write. A refused
// write writes nothing, and the envelope carries the count the press read. A
// read of another cart than the order names takes the count the leg read: the
// order's bin can be the incoming cart
// (TestRuntimeBinding_ReleaseDoesNotPreloadIncomingBin). No release sends a
// stream fence.
func TestReleaseCount_GoesOnlyToTheCartThePressRead(t *testing.T) {
	t.Parallel()
	const a, b = int64(4401), int64(4402)
	type change func(t *testing.T, eng *Engine, nodeID int64)
	bindB := func(t *testing.T, eng *Engine, nodeID int64) {
		t.Helper()
		testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, binPtr(b), 1, 40), "B lands at 40")
	}
	emptySeat := func(t *testing.T, eng *Engine, nodeID int64) {
		t.Helper()
		testutil.MustNoErr(t, eng.db.ClearProcessNodeActiveBinAndCount(nodeID), "A leaves")
	}
	restampA := func(t *testing.T, eng *Engine, nodeID int64) {
		t.Helper()
		_, err := eng.db.Exec(`UPDATE process_node_runtime_states SET active_bin_epoch = 4, remaining_uop_cached = 0
			WHERE process_node_id = ?`, nodeID)
		testutil.MustNoErr(t, err, "Core's clear restamps A")
	}
	for _, c := range []struct {
		name       string
		noSink     bool
		beforeRead change // the seat as the press finds it
		afterRead  change // what lands between the press's read and its write
		released   int64  // the cart the press releases; 0 names none
		count      int
		fromSeat   bool
		lands      bool
		wantSent   int   // the count the envelope carries
		wantBin    int64 // 0: none
		wantCount  int
	}{
		{name: "released empty, A stands", released: a, lands: true,
			wantBin: a},
		{name: "released empty, B landed after the read", afterRead: bindB, released: a,
			wantBin: b, wantCount: 40},
		{name: "the seat's count, A stands", released: a, count: 25, fromSeat: true, lands: true,
			wantSent: 25, wantBin: a, wantCount: 25},
		{name: "the seat's count, B landed after the read", afterRead: bindB, released: a, count: 25, fromSeat: true,
			wantSent: 25, wantBin: b, wantCount: 40},
		{name: "released with 5, A stands", released: a, count: 5, lands: true,
			wantSent: 5, wantBin: a, wantCount: 5},
		{name: "the seat read B, the order names A, released with 5", beforeRead: bindB, released: a, count: 5,
			lands: true, wantSent: 5, wantBin: b, wantCount: 5},
		{name: "no cart read, none since", beforeRead: emptySeat, count: 5, lands: true,
			wantSent: 5, wantCount: 5},
		{name: "no cart read, B landed after the read", beforeRead: emptySeat, afterRead: bindB, count: 5,
			wantSent: 5, wantBin: b, wantCount: 40},
		{name: "A restamped after the read", afterRead: restampA, released: a, count: 5,
			wantSent: 5, wantBin: a},
		{name: "no accumulator control: A stands", noSink: true, released: a, count: 5, lands: true,
			wantSent: 5, wantBin: a, wantCount: 5},
		{name: "no accumulator: B landed after the read", noSink: true, afterRead: bindB, released: a, count: 5,
			wantSent: 5, wantBin: b, wantCount: 40},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, nodeID, _, _ := fenceFixture(t, "REL-OWN")
			if c.noSink {
				eng.SetInventoryDeltaSink(nil)
			}
			node, err := eng.db.GetProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the node")
			if c.beforeRead != nil {
				c.beforeRead(t, eng, nodeID)
			}
			read := runtimeOf(t, eng, nodeID)
			if c.afterRead != nil {
				c.afterRead(t, eng, nodeID)
			}

			sent, ref := eng.writeReleaseCount(0, node, read, c.released, c.count, c.fromSeat, false)

			if sent != c.wantSent {
				t.Errorf("the envelope carries %d, want %d", sent, c.wantSent)
			}
			if wrote := ref != (stationlog.Ref{}); wrote != c.lands {
				t.Errorf("the release wrote its RELEASE row: %t (%+v), want %t: a refused write writes nothing", wrote, ref, c.lands)
			}
			s := readReleaseSeat(t, eng, nodeID)
			if s.bin.Valid != (c.wantBin != 0) || s.bin.Int64 != c.wantBin || s.count != c.wantCount {
				t.Errorf("the seat reads bin %v count %d, want bin %d count %d", s.bin, s.count, c.wantBin, c.wantCount)
			}
		})
	}
}

// TestReleaseCount_ARefusedWriteSaysWhichCarts: a release count the seat
// refuses, and a number Core set for another bin, are each said in one line naming
// the writer, the node, the cart the press read (or Core named) and the cart the
// seat holds (Engine.logRefusedCartWrite), the line the
// sim's ledger counts by writer (scripts/sim-4x2.sh refused_cart_writes). Not
// parallel: it captures the stdlib logger.
func TestReleaseCount_ARefusedWriteSaysWhichCarts(t *testing.T) {
	eng, nodeID, _, binID := fenceFixture(t, "REL-SAYS")
	node, err := eng.db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the node")
	read := runtimeOf(t, eng, nodeID)
	landed := binID + 1
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, &landed, 1, 40), "B lands")
	buf := captureLog(t)
	eng.writeReleaseCount(0, node, read, binID, 5, false, false)
	want := "cart write refused: release count at node REL-SAYS was for bin 4401 epoch 3; the seat holds bin 4402 epoch 1"
	if got := buf.String(); !strings.Contains(got, want) {
		t.Errorf("the refused release logged %q, want a line containing %q", got, want)
	}
	count := atSeat(eng, nodeID, answered(binID, 4, 7))
	count.writer = "Record Count"
	if _, _, err := eng.countAtRow(count); err != nil {
		t.Fatalf("Core's count: %v", err)
	}
	want = "cart write refused: Record Count at node REL-SAYS was for bin 4401; the seat holds bin 4402 epoch 1"
	if got := buf.String(); !strings.Contains(got, want) {
		t.Errorf("the refused count logged %q, want a line containing %q", got, want)
	}
}

// TestCarrierLeftIfBound_ALandingInTheWindowStands: an admin Move's Released
// announcement for bin 4401 reads the seat (4401 bound, the check passes) and
// then waits on countMu. In that window another carrier lands on the seat. When
// the lock is let go the clear must find 4401 gone and leave the landed carrier
// with its pointer and its count: the check and the clear are one statement.
// The clear of whatever is bound zeroed it.
func TestCarrierLeftIfBound_ALandingInTheWindowStands(t *testing.T) {
	t.Parallel()
	const coreNode = "LOCK-WINDOW"
	eng, nodeID, _, binID := fenceFixture(t, coreNode)
	landed := binID + 1
	eng.countMu.Lock()
	done := make(chan struct{})
	go func() {
		eng.HandleUOPAdjustment(protocol.UOPAdjustment{
			BinID: binID, CoreNodeName: coreNode, Released: true, Epoch: 3, Actor: "admin-under-test",
		})
		close(done)
	}()
	time.Sleep(200 * time.Millisecond) // the handler has read the seat and waits on the lock
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, &landed, 7, 40), "land another carrier")
	eng.countMu.Unlock()
	<-done
	rt, err := eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the seat")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != landed || rt.RemainingUOPCached != 40 {
		t.Errorf("after bin %d's release: seat bound to %v at %d; want the carrier that landed, %d at 40",
			binID, rt.ActiveBinID, rt.RemainingUOPCached, landed)
	}
	// With the named carrier still bound, the same verb clears it.
	left, err := eng.carrierLeftIfBound(nodeID, coreNode, landed, 0)
	testutil.MustNoErr(t, err, "clear the bound carrier")
	rt, err = eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the seat")
	if !left || rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 {
		t.Errorf("clearing the bound %d: left=%v, seat %v at %d; want cleared to 0", landed, left, rt.ActiveBinID, rt.RemainingUOPCached)
	}
}
