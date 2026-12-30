package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	ordermgr "shingoedge/orders"
	"shingoedge/store/stationlog"
)

// A release's count and its log row are one instant. The RELEASE row is
// written at the commit, under countMu; the count with nothing typed used to
// be the leg's plan-time read of the seat, and between the two sits the act's
// Core round trip for the release point. A stroke in that gap was below the
// row and outside the count, so both books agreed on a count high by the
// stroke.

// strokeDuringTheAct builds a steady consume swap with its evac staged and
// has the fake Core's release-point answer record one stroke at the seat
// before it answers: a stroke between the leg's runtime read and its commit.
func strokeDuringTheAct(t *testing.T) *relHarness {
	t.Helper()
	h := newRelHarness(t)
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume},
		"evac", protocol.StatusStaged, "supply", protocol.StatusDispatched)(h)
	style, err := h.db.GetActiveStyleID(h.processID)
	testutil.MustNoErr(t, err, "read the active style")
	h.core.mu.Lock()
	answer := h.core.points
	h.core.points = func(req protocol.ReleasePointsRequest) protocol.ReleasePointsResponse {
		countStrokes(h.eng, CounterDeltaEvent{ProcessID: h.processID, StyleID: *style, Delta: 1})
		return answer(req)
	}
	h.core.mu.Unlock()
	h.mark()
	return h
}

// TestRelease_AStrokeDuringTheActIsInTheDeclaredCount: the seat reads 42 when
// the leg is planned, one stroke lands while the act asks Core for the release
// point, and the release declares 41 — on the envelope, on the wire
// disposition and on the seat — at a RELEASE row above the stroke's draw row,
// with no stream fence. An untouched
// pre-fill (42 sent back as suggested) is Shingo's number and takes the seat's
// count, with the suggestion set to it (no override row at Core); a count the
// person changed, or one sent with no suggestion, is kept.
func TestRelease_AStrokeDuringTheActIsInTheDeclaredCount(t *testing.T) {
	t.Parallel()
	n := func(v int) *int { return &v }
	cases := []struct {
		name             string
		count, suggested *int
		want             int
		wantSuggested    int
		wantSeatAfter    int
	}{
		{name: "no count", want: fxCount - 1, wantSuggested: -1, wantSeatAfter: fxCount - 1},
		{name: "the untouched pre-fill", count: n(fxCount), suggested: n(fxCount),
			want: fxCount - 1, wantSuggested: fxCount - 1, wantSeatAfter: fxCount - 1},
		{name: "a changed count", count: n(30), suggested: n(fxCount),
			want: 30, wantSuggested: fxCount, wantSeatAfter: 30},
		{name: "a count with no suggestion", count: n(fxCount),
			want: fxCount, wantSuggested: -1, wantSeatAfter: fxCount},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := strokeDuringTheAct(t)
			before, err := h.db.GetProcessNodeRuntime(h.nodeID)
			testutil.MustNoErr(t, err, "read the seat before")
			disp := ReleaseDisposition{Mode: DispositionSendPartialBack, PartialCount: c.count,
				PartialCountSuggested: c.suggested, CalledBy: "operator"}
			testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), disp), "release the evac")
			envs := h.releaseEnvelopes()["evac"]
			if len(envs) != 1 {
				t.Fatalf("the evac got %d OrderRelease envelopes, want 1", len(envs))
			}
			rel := envs[0]
			if rel.RemainingUOP == nil || *rel.RemainingUOP != c.want {
				t.Errorf("RemainingUOP = %v, want %d", deref(rel.RemainingUOP), c.want)
			}
			if d := rel.Disposition; d == nil || d.Kind != protocol.DispositionReleasePartial || d.Count != c.want {
				t.Errorf("disposition = %+v, want release_partial count %d", d, c.want)
			} else if got := deref(d.CountSuggested); got != c.wantSuggested {
				t.Errorf("disposition CountSuggested = %d, want %d (-1: none)", got, c.wantSuggested)
			} else {
				// The count names its RELEASE row and the seat's generation.
				var kind, body string
				err := h.db.QueryRow(`SELECT kind, body FROM station_log WHERE era = ? AND id = ?`, d.LogEra, d.LogID).Scan(&kind, &body)
				if err != nil || kind != "release" || !strings.Contains(body, fmt.Sprintf(`"count":%d`, c.want)) {
					t.Errorf("the disposition names log row (%d, %d): %s %s (%v), want the release row of count %d",
						d.LogEra, d.LogID, kind, body, err, c.want)
				}
				if d.Gen != before.ActiveBinEpoch {
					t.Errorf("the disposition's generation = %d, want the seat's, %d", d.Gen, before.ActiveBinEpoch)
				}
				var draws int
				testutil.MustNoErr(t, h.db.QueryRow(`SELECT COUNT(*) FROM station_log WHERE kind = 'draw'
					AND json_extract(body, '$.seat') = ? AND era = ? AND id < ?`, h.nodeID, d.LogEra, d.LogID).Scan(&draws),
					"the stroke's draw row")
				if draws != 1 {
					t.Errorf("%d draw rows of the seat below the release row, want 1: the stroke is below the row", draws)
				}
			}
			if rel.AsOf != nil {
				t.Errorf("the release carries a stream fence %+v, want none: its count stands at its log row", rel.AsOf)
			}
			rt, err := h.db.GetProcessNodeRuntime(h.nodeID)
			testutil.MustNoErr(t, err, "read the seat")
			if rt.RemainingUOPCached != c.wantSeatAfter {
				t.Errorf("seat after the release = %d, want %d (the count declared)", rt.RemainingUOPCached, c.wantSeatAfter)
			}
		})
	}
}

// landingDuringTheAct builds the same consume swap as strokeDuringTheAct and
// has the fake Core's release-point answer bring another cart (bin landed, at
// 40, stamped) onto the seat first, through the landing door: a cart that
// lands between the leg's read of the seat (fxBin at fxCount) and its commit,
// as a late landing on the Kafka loop does while a press runs over HTTP.
func landingDuringTheAct(t *testing.T, landed int64) *relHarness {
	t.Helper()
	h := newRelHarness(t)
	pairAt(pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume},
		"evac", protocol.StatusStaged, "supply", protocol.StatusDispatched)(h)
	supply := h.order("supply").UUID
	h.core.mu.Lock()
	answer := h.core.points
	h.core.points = func(req protocol.ReleasePointsRequest) protocol.ReleasePointsResponse {
		h.eng.HandleBinLanded(protocol.BinLanded{CoreNodeName: fxPress, BinID: landed, Count: 40, Epoch: 1,
			PlacedSeq: 77, OrderUUID: supply})
		return answer(req)
	}
	h.core.mu.Unlock()
	h.mark()
	return h
}

// TestRelease_ACartLandedDuringTheActKeepsItsCount: the leg reads fxBin on
// the seat at 42, and another cart lands at 40 while the act asks Core for the
// release point. The release's count was for fxBin, so it lands on no cart:
// the landed cart keeps its 40, and the
// envelope carries the count the press read (the typed 5, or the seat's 42 as
// the leg read it) with no fence, so Core ends the released cart's generation
// at the release. Scar: a release's count written by place went onto the
// next cart, and with no typed count the next cart's count went on the wire
// as the released one's, fenced as the released one.
func TestRelease_ACartLandedDuringTheActKeepsItsCount(t *testing.T) {
	t.Parallel()
	n := func(v int) *int { return &v }
	const landed = fxBin + 50
	for _, c := range []struct {
		name  string
		count *int
		want  int
	}{
		{name: "a typed count", count: n(5), want: 5},
		{name: "no count", want: fxCount},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := landingDuringTheAct(t, landed)
			disp := ReleaseDisposition{Mode: DispositionSendPartialBack, PartialCount: c.count, CalledBy: "operator"}
			testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), disp), "release the evac")
			envs := h.releaseEnvelopes()["evac"]
			if len(envs) != 1 {
				t.Fatalf("the evac got %d OrderRelease envelopes, want 1", len(envs))
			}
			rel := envs[0]
			if rel.RemainingUOP == nil || *rel.RemainingUOP != c.want {
				t.Errorf("RemainingUOP = %d, want %d: the count the press read", deref(rel.RemainingUOP), c.want)
			}
			if rel.AsOf != nil {
				t.Errorf("the release carries a fence for bin %d epoch %d, want none: its count landed on no cart",
					rel.AsOf.BinID, rel.AsOf.Epoch)
			}
			s := readReleaseSeat(t, h.eng, h.nodeID)
			if !s.bin.Valid || s.bin.Int64 != landed || s.count != 40 {
				t.Errorf("the seat reads bin %v at %d, want the landed %d at 40", s.bin, s.count, landed)
			}
		})
	}
}

// releaseSeat is the seat as the release pins read it back: the cart bound
// and its count.
type releaseSeat struct {
	bin   sql.NullInt64
	count int
}

func readReleaseSeat(t *testing.T, eng *Engine, nodeID int64) releaseSeat {
	t.Helper()
	var s releaseSeat
	testutil.MustNoErr(t, eng.db.QueryRow(`SELECT active_bin_id, remaining_uop_cached
		FROM process_node_runtime_states WHERE process_node_id = ?`, nodeID).Scan(&s.bin, &s.count), "read the seat")
	return s
}

// deref reads an optional count for a message; -1 for none.
func deref(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

// releaseRowOf is the seat's last RELEASE row in the log.
func releaseRowOf(t *testing.T, h *relHarness) stationlog.Release {
	t.Helper()
	var body string
	err := h.db.QueryRow(`SELECT body FROM station_log WHERE kind = ? AND json_extract(body, '$.seat') = ?
		ORDER BY era DESC, id DESC LIMIT 1`, stationlog.KindRelease, h.nodeID).Scan(&body)
	testutil.MustNoErr(t, err, "the seat's release row")
	var rel stationlog.Release
	testutil.MustNoErr(t, json.Unmarshal([]byte(body), &rel), "decode the release row")
	return rel
}

// TestRelease_TheSeatReadsTheReleasedCount: after a consume RELEASE the seat
// still holds its cart (until the lift), at the count the RELEASE row
// declares, so a counter stop that follows the RELEASE keeps (in the seats'
// told stamps' query, processes.ToldStamps) the released number: the seat's
// count less the row's is 0, whichever release the offer gave. The produce
// RELEASE closes the cart: the seat holds none, at 0, and the row declares
// the cart's shipped count.
func TestRelease_TheSeatReadsTheReleasedCount(t *testing.T) {
	t.Parallel()
	n := func(v int) *int { return &v }
	S := protocol.StatusStaged
	consume := pairAt(pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}, "evac", S, "supply", protocol.StatusDispatched)
	cases := []struct {
		name string
		disp ReleaseDisposition
		want int
	}{
		{name: "RELEASE PARTIAL at the station's number", want: fxCount, disp: ReleaseDisposition{Mode: DispositionSendPartialBack,
			PartialCount: n(fxCount), PartialCountSuggested: n(fxCount), CalledBy: "operator"}},
		{name: "a typed partial", want: 30, disp: ReleaseDisposition{Mode: DispositionSendPartialBack,
			PartialCount: n(30), PartialCountSuggested: n(fxCount), CalledBy: "operator"}},
		{name: "RELEASE EMPTY", want: 0, disp: dispEmpty},
		{name: "BIN EMPTY (UNDER COUNT)", want: 0, disp: dispUnder},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			consume(h)
			testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), c.disp), "release the evac")
			rel := releaseRowOf(t, h)
			rt, err := h.db.GetProcessNodeRuntime(h.nodeID)
			testutil.MustNoErr(t, err, "read the seat")
			if rel.Count != c.want || rt.RemainingUOPCached != rel.Count {
				t.Errorf("the release row declares %d and the seat reads %d, want both %d: the seat's count less the row's is 0",
					rel.Count, rt.RemainingUOPCached, c.want)
			}
			if rt.ActiveBinID == nil || *rt.ActiveBinID != fxBin || rel.Cart != fxBin {
				t.Errorf("the seat's cart after the release = %v, the row's %d, want %d on both: the seat holds its cart until the lift",
					rt.ActiveBinID, rel.Cart, fxBin)
			}
		})
	}
	t.Run("the produce RELEASE", func(t *testing.T) {
		t.Parallel()
		h := newRelHarness(t)
		withCurtain(curtainSafe, pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", S, "supply", S))(h)
		before, err := h.db.GetProcessNodeRuntime(h.nodeID)
		testutil.MustNoErr(t, err, "read the seat before")
		testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispNone), "release the pair")
		rel := releaseRowOf(t, h)
		rt, err := h.db.GetProcessNodeRuntime(h.nodeID)
		testutil.MustNoErr(t, err, "read the seat")
		if !rel.Close || rel.Count != before.RemainingUOPCached {
			t.Errorf("the produce release row: close %v, count %d, want close and the cart's count, %d", rel.Close, rel.Count, before.RemainingUOPCached)
		}
		if rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 {
			t.Errorf("the seat after the produce release holds cart %v at %d, want none at 0", rt.ActiveBinID, rt.RemainingUOPCached)
		}
	})
}

// presses is a person's COUNT of n parts at the front node, which waits for Core.
func presses(n int) func(h *relHarness) error {
	return func(h *relHarness) error {
		h.t.Helper()
		err := h.eng.RecordBinCount(h.nodeID, ordermgr.SeenBin{ID: fxBin, Epoch: 1}, n, "pat")
		if acts := actsIn(h.t, h.eng); !errors.Is(err, ErrAskPending) || len(acts) == 0 || acts[len(acts)-1].Answer != nil {
			h.t.Fatalf("COUNT %d = %v with %d in the log, want it waiting there", n, err, len(acts))
		}
		return nil
	}
}

// startsAgain is the station started again: Core's list of kinds comes after it.
func startsAgain(h *relHarness) error {
	h.restart()
	coreIsAway(h)
	return nil
}

// coreIsAway has h's Core one that takes presses as rows of the log, and answers none.
func coreIsAway(h *relHarness) {
	h.t.Helper()
	bridge, ok := h.eng.asks.waitClock.(*askBridge)
	if !ok {
		h.t.Fatal("fixture: no stub Core is bridged")
	}
	bridge.url = ""
	setAskClock(h.eng, waitRunOut{clock.Real()})
	shipsItsLog(h.eng)
	takesActs(h.eng, actKinds...)
}

// takesPresses is coreIsAway, the front node's bin drawn at generation 1.
func takesPresses(h *relHarness) {
	h.t.Helper()
	holdActableBins(h.t, h.eng, protocol.NodeBinsRow{Node: fxPress, BinID: fxBin, PayloadCode: fxPart, Epoch: 1, Stocked: true, Occupied: true})
	coreIsAway(h)
}

// TestRelease_ReadsThePressThatWaits: a person counts 31 in a bin the seat has at
// 20, Core is away, the line draws, and RELEASE is pressed. The bin leaves with what
// was counted, less what was drawn since: on the tile the person reads, on the
// envelope, at the seat and in the row of the log. A number the person changes on
// the RELEASE's screen is kept. A RELEASE Core refuses puts that number back, not the
// seat's from before the COUNT, and the COUNT's late answer changes neither.
func TestRelease_ReadsThePressThatWaits(t *testing.T) {
	t.Parallel()
	refused, typed := refuse("evac", "invalid_state"), 15
	for _, c := range []struct {
		name   string
		before func(h *relHarness) error
		typed  *int
		tile   int // what the tile reads before the RELEASE
		want   int // what the RELEASE declares
		back   int // the seat, once Core has refused it
	}{
		{"none", ticks(3), nil, 17, 17, 17},
		{"a COUNT", seq(presses(31), ticks(3)), nil, 28, 28, 28},
		{"a COUNT, and another number at the RELEASE", seq(presses(31), ticks(3)), &typed, 28, 15, 28},
		{"two COUNTs", seq(presses(31), ticks(3), presses(40), ticks(2)), nil, 38, 38, 38},
		{"a COUNT, and the station started again", seq(presses(31), ticks(3), startsAgain, ticks(1)), nil, 27, 27, 27},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := versionedPairAtItsWaits(t)
			takesPresses(h)
			testutil.MustNoErr(t, c.before(h), "before the RELEASE")
			if got := h.tile().Runtime.RemainingUOPCached; got != c.tile {
				t.Errorf("before the RELEASE the tile reads %d, want %d", got, c.tile)
			}
			h.mark()
			disp := ReleaseDisposition{Mode: DispositionSendPartialBack, PartialCount: c.typed, CalledBy: "operator"}
			testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), disp), "the RELEASE")
			rel := h.releaseEnvelopes()["evac"]
			if len(rel) != 1 || rel[0].Disposition == nil {
				t.Fatalf("the RELEASE sends %+v, want one with its disposition", rel)
			}
			if n, d := deref(rel[0].RemainingUOP), rel[0].Disposition.Count; n != c.want || d != c.want {
				t.Errorf("the RELEASE sends %d and a partial of %d, want %d", n, d, c.want)
			}
			if seat, tile := remainingUOP(t, h.db, h.nodeID), h.tile().Runtime.RemainingUOPCached; seat != c.want || tile != c.want {
				t.Errorf("after the RELEASE the seat reads %d and the tile %d, want %d", seat, tile, c.want)
			}
			if got := asPressed(startedSince(t, h.eng), runtimeOf(t, h.eng, h.nodeID)).RemainingUOPCached; got != c.want {
				t.Errorf("the station started again after the RELEASE, the tile reads %d, want %d", got, c.want)
			}
			testutil.MustNoErr(t, refused(h), "Core refuses it")
			if got := remainingUOP(t, h.db, h.nodeID); got != c.back {
				t.Errorf("the RELEASE refused, the seat reads %d, want %d", got, c.back)
			}
			for _, act := range actsIn(t, h.eng) {
				n := 31
				if a, err := pressOfAct(&act); err == nil {
					n = a.count.ActualUOP
				}
				actAnswered(t, h.eng, act, protocol.AnswerOK, protocol.BinCountResponse{Status: "ok", BinID: fxBin, DeltaEpoch: 1, UOPRemaining: n}, "", &n, act.Ref)
			}
			if got := remainingUOP(t, h.db, h.nodeID); got != c.back || len(h.eng.LocalNodeBins().Presses) != 0 {
				t.Errorf("answered late, the seat reads %d with %d presses out, want %d and none", got, len(h.eng.LocalNodeBins().Presses), c.back)
			}
		})
	}
}

// TestRelease_EveryDoorReadsThePressThatWaits: the other ways a bin leaves on the
// seat's own count read a COUNT that waits as the evac's RELEASE does: the filled
// bin a press lets go, the Material page's, and a changeover's of a bin the seat had
// at none, which goes as a partial.
func TestRelease_EveryDoorReadsThePressThatWaits(t *testing.T) {
	t.Parallel()
	consume, staged := protocol.ClaimRoleConsume, protocol.StatusStaged
	for _, c := range []struct {
		name  string
		build func(h *relHarness)
		door  func(h *relHarness) error
		sends func(h *relHarness) []int
		want  int
	}{
		{"a pair's, of a filled bin", pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", staged, "supply", staged),
			func(h *relHarness) error { return h.eng.ReleaseStagedOrders(h.nodeID, dispNone) },
			func(h *relHarness) (n []int) {
				sent, _ := listIngests(h.t, h.db)
				for _, in := range sent {
					n = append(n, int(in.Quantity))
				}
				return n
			}, 33},
		{"the Material page's", func(h *relHarness) { h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot}) },
			func(h *relHarness) error { _, err := h.eng.ReleaseNodePartial(h.nodeID, 1); return err },
			func(h *relHarness) (n []int) {
				for _, m := range sentMoves(h.t, h.db)[fxPress] {
					n = append(n, deref(m.RemainingUOP))
				}
				return n
			}, 33},
		{"a changeover's", atCount(0, coAt(coSpec{mode: protocol.SwapModeTwoRobot, role: consume}, "evac", staged, "supply", staged)),
			func(h *relHarness) error {
				_, err := h.eng.ReleaseChangeoverWait(h.processID, dispNone)
				return err
			},
			func(h *relHarness) (n []int) {
				for _, rel := range h.releaseEnvelopes()["evac"] {
					n = append(n, deref(rel.RemainingUOP))
				}
				return n
			}, 29},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			c.build(h)
			takesPresses(h)
			testutil.MustNoErr(t, seq(presses(31), ticks(2))(h), "before the RELEASE")
			h.mark()
			testutil.MustNoErr(t, c.door(h), "the RELEASE")
			if got := c.sends(h); len(got) != 1 || got[0] != c.want {
				t.Errorf("the bin leaves with %v, want %d", got, c.want)
			}
		})
	}
}
