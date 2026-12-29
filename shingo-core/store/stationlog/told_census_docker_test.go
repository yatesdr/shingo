//go:build docker

package stationlog_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/audit"
	"shingocore/store/stationlog"
)

// The told census, Core's half: what Core does with the draws of a seat that
// holds a cart with no told stamp. Such a draw stands unjudged (DESIGN M6 row
// 0) with no stay, so the fold's rule (Declaration.precedes) counts it only on
// a cart whose latest declaration is at the drawing station, before the
// draw's row; one made at no station, or at another, is compared by stamp,
// and no stay is above it. The Edge's half, which seats hold such a cart, is
// shingo-edge's TestToldCensus_* (engine/told_census_test.go); the seam is the
// draw body's told, null for none.

// untoldDraws is n of consumeDraw's rows for cart with no told stamp, the
// body's told null as the Edge writes a seat's told_seq NULL, as page rows.
func (w *judgedWorld) untoldDraws(n int, cart int64) []any {
	w.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: cart != 0, CartPart: "PART-A", CartPartRecorded: cart != 0, Count: 10}
	b, err := json.Marshal(map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": cart, "told": nil})
	testutil.MustNoErr(w.t, err, "an untold draw")
	var rs []any
	for range n {
		rs = append(rs, "draw", json.RawMessage(b))
	}
	return rs
}

// TestToldCensus_AnUntoldDrawCountsOnlyAfterADeclarationAtItsOwnStation: the
// station's seat is empty and has drawn twice on no cart (rows 1-2) when cart
// X, 30, standing at its node (placed at 7951 and up), is counted 24, and the seat
// binds X with no told stamp: a person's count or a hand LOAD at the empty
// seat, a restored seat. Its next two draws (rows 3-4) stand at row 0 on X.
// Core counts them, 22, when the count is X's latest declaration at the
// station: a count at Core at a node the station alone claims, anchored at its
// applied row (also v213's), or one at the station's own row. Core keeps 24,
// and X folds to 24, when it is at none (a count or v213 at a node no station
// claimed then, a seat made there later) or at another station's node.
func TestToldCensus_AnUntoldDrawCountsOnlyAfterADeclarationAtItsOwnStation(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, tc := range []struct {
		name    string
		declare func(w, other *judgedWorld, x int64) string // the declaration's anchor, as declarations reads it
		want    int
	}{
		{"a count at Core at a node the station alone claims", func(w, _ *judgedWorld, x int64) string {
			w.claim()
			w.declare(x, 24, audit.OpCycleCount, 0)
			return w.station + "@1/2|false"
		}, 22},
		{"a count at the station's own row", func(w, _ *judgedWorld, x int64) string {
			w.claim()
			w.declare(x, 24, audit.OpCycleCount, 2)
			return w.station + "@1/2|true"
		}, 22},
		{"a count at Core at a node no station claims", func(w, _ *judgedWorld, x int64) string {
			w.declare(x, 24, audit.OpCycleCount, 0)
			w.claim()
			return "-|false"
		}, 24},
		{"a count at Core at another station's node", func(w, other *judgedWorld, x int64) string {
			w.claim()
			other.claim()
			w.standAt(x, other.nodeID)
			other.declare(x, 24, audit.OpCycleCount, 0)
			w.standAt(x, w.nodeID)
			return other.station + "@1/0|false"
		}, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newJudgedWorld(t, db, fmt.Sprintf("edge-census-untold-%d.line", i), fmt.Sprintf("CENSUS-UNTOLD-%d", i))
			other := newJudgedWorld(t, db, fmt.Sprintf("edge-census-other-%d.line", i), fmt.Sprintf("CENSUS-OTHER-%d", i))
			x := w.cart("PART-A")
			w.setCount(x, 30)
			w.standAt(x, w.nodeID)
			w.arrive(7951+int64(i), x, 0)
			applyCounting(t, db, w.station, w.page(1, "draw", w.noCartDraw(1, nil), "draw", w.noCartDraw(1, nil)))
			w.setCount(x, 24)
			at := tc.declare(w, other, x)
			if got, want := w.declarations(x), []string{"cycle_count|24|" + at}; !reflect.DeepEqual(got, want) {
				t.Fatalf("X's declarations are %q, want %q", got, want)
			}
			applyCounting(t, db, w.station, w.page(3, w.untoldDraws(2, x)...))
			var wantRows []string
			for id := 3; id <= 4; id++ {
				wantRows = append(wantRows, fmt.Sprintf("%d|draw|0|stands|%d|-1|-|", id, x))
			}
			if got := w.verdicts()[2:]; !reflect.DeepEqual(got, wantRows) {
				t.Errorf("the untold draws' verdicts are %q, want %q: row 0, standing on X", got, wantRows)
			}
			if f := w.fold(x); w.count(x) != tc.want || f.Count != tc.want {
				t.Errorf("Core counts X %d and X folds to %+v, want both %d", w.count(x), f, tc.want)
			}
		})
	}
}

// TestToldCensus_ARestoredSeatsUntoldDrawsCountOnlyOnACartDeclaredAtItsStation:
// a seat holds cart X, 30, with no told stamp and draws on it four times
// (rows 1-4 of era 1). The Pi is restored from a backup at row 2: Core closes
// era 1 before row 3, keeps what it counted there, and takes era 2, where the
// restored seat, still untold, draws twice more. With X counted at Core at a
// node the station alone claims (era 1, row 0; also v213's), Core counts every
// draw, era 2's above the declaration's era: 24. With X counted at Core before
// the station claimed the node (no anchor), Core counts none in either era
// and keeps 30. Either way the close lists X among the bins a person should
// count (RestoredBins, /inventory's "station restored").
func TestToldCensus_ARestoredSeatsUntoldDrawsCountOnlyOnACartDeclaredAtItsStation(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, tc := range []struct {
		name        string
		claimsFirst bool // the station claims the node before X is counted
		era1, era2  int
		counted     [2]string // era 2's rows' counts at Core, "-" for none
	}{
		{"X declared at its station", true, 26, 24, [2]string{"25", "24"}},
		{"X declared at none", false, 30, 30, [2]string{"-", "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newJudgedWorld(t, db, fmt.Sprintf("edge-census-restored-%d.line", i),
				fmt.Sprintf("CENSUS-RESTORED-%d", i))
			x := w.cart("PART-A")
			w.setCount(x, 30)
			w.standAt(x, w.nodeID)
			w.arrive(7961+int64(i), x, 0)
			if tc.claimsFirst {
				w.claim()
				w.declare(x, 30, audit.OpCycleCount, 0)
			} else {
				w.declare(x, 30, audit.OpCycleCount, 0)
				w.claim()
			}
			applyCounting(t, db, w.station, w.page(1, w.untoldDraws(4, x)...))
			if got := w.count(x); got != tc.era1 {
				t.Fatalf("after era 1's four untold draws Core counts X %d, want %d", got, tc.era1)
			}
			ans, err := db.AnswerLogHeartbeat(w.station, protocol.LogHead{Era: 1, Head: 2})
			testutil.MustNoErr(t, err, "the restored Pi's heartbeat")
			if !ans.Closed || ans.Era != 2 || ans.Rekey == nil || ans.Rekey.From != 3 {
				t.Fatalf("the restored Pi's heartbeat: %+v, want era 1 closed before row 3 and era 2 named", ans)
			}
			applyCounting(t, db, w.station, w.page2(1, w.untoldDraws(2, x)...))
			want := []string{fmt.Sprintf("1|draw|0|stands|%d|-1|-||%s", x, tc.counted[0]),
				fmt.Sprintf("2|draw|0|stands|%d|-1|-||%s", x, tc.counted[1])}
			if got := w.eraVerdicts(2); !reflect.DeepEqual(got, want) {
				t.Errorf("era 2's verdicts are %q, want %q: row 0, standing on X", got, want)
			}
			if f := w.fold(x); w.count(x) != tc.era2 || f.Count != tc.era2 {
				t.Errorf("Core counts X %d and X folds to %+v after era 2's draws, want both %d", w.count(x), f, tc.era2)
			}
			restored, err := stationlog.RestoredBins(db.DB, audit.OpCycleCount)
			testutil.MustNoErr(t, err, "the bins the close touched")
			listed := false
			for _, b := range restored {
				listed = listed || b.ID == x
			}
			if !listed {
				t.Errorf("the bins the close touched are %+v, want X (%d) among them", restored, x)
			}
		})
	}
}

// TestToldCensus_APreUpgradeSeatsDrawToldZeroIsJudgedAtRowThreeAndCounts: a
// seat holding a cart at the Edge's upgrade with no placed_seq starts told 0
// (shingo-edge v68), never none. Cart X, 24, stands at its node by the
// upgrade's placement (7971, v199's); the station's log starts with its
// cutover row, which declares X there (row 1). Two draws told 0 above it are
// judged at row 3 (the upgrade's placement is before every told stamp, and X
// is the cart after it), stand on X, and count: 22.
func TestToldCensus_APreUpgradeSeatsDrawToldZeroIsJudgedAtRowThreeAndCounts(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := newJudgedWorld(t, db, "edge-census-upgrade.line", "CENSUS-UPGRADE")
	w.claim()
	w.beforeFirstPage()
	x := w.cart("PART-A")
	w.setCount(x, 24)
	w.standAt(x, w.nodeID)
	w.upgradePlacement(7971, x)
	w.scope(x, 1, 2, -2)
	w.firstHeartbeat()
	applyCounting(t, db, w.station, w.page(1, append([]any{stationlog.KindCutover, cutoverRow(t)},
		w.draws(2, x, 0)...)...))
	want := []string{fmt.Sprintf("2|draw|3|stands|%d|-1|-|", x), fmt.Sprintf("3|draw|3|stands|%d|-1|-|", x)}
	if got := w.verdicts(); !reflect.DeepEqual(got, want) {
		t.Errorf("the draws told 0 are judged %q, want %q: row 3, standing on X", got, want)
	}
	if f := w.fold(x); w.count(x) != 22 || f.Count != 22 {
		t.Errorf("Core counts X %d and X folds to %+v, want both 22: the cutover's 24 less two draws", w.count(x), f)
	}
}

// TestToldCensus_AClosedSeatsHeldStrokeCountsNothingAtCore: a seat holding
// only cart X, which a RELEASE closed, holds its stroke for the next cart:
// the draw names X, charging nothing. Told none, it stands at row 0; told 0
// (v70's start for a closed seat, X standing by the upgrade's placement), at
// row 3. Either way Core counts nothing to X, which keeps 30.
func TestToldCensus_AClosedSeatsHeldStrokeCountsNothingAtCore(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleProduce}, Part: "PART-A",
		Parts: 1, CartComing: true}
	out := protocol.Stroke(in)
	if out.Kind != protocol.StrokeHeld || out.Charge != 0 {
		t.Fatalf("fixture: the stroke at the closed seat is %+v, want held, charging nothing", out)
	}
	zero := int64(0)
	for i, tc := range []struct {
		name string
		told *int64
		row  int
	}{
		{"told none", nil, 0},
		{"told 0", &zero, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newJudgedWorld(t, db, fmt.Sprintf("edge-census-closed-%d.line", i), fmt.Sprintf("CENSUS-CLOSED-%d", i))
			w.claim()
			x := w.cart("PART-A")
			w.setCount(x, 30)
			w.standAt(x, w.nodeID)
			w.upgradePlacement(7981+int64(i), x)
			w.declare(x, 30, audit.OpReleasedPartial, 0)
			body := map[string]any{"seat": 11, "node": w.node, "rule": protocol.CountRuleVersion, "in": in, "out": out,
				"cart": x, "closed": true, "told": tc.told}
			b, err := json.Marshal(body)
			testutil.MustNoErr(t, err, "a held draw")
			applyCounting(t, db, w.station, w.page(1, "draw", json.RawMessage(b)))
			want := []string{fmt.Sprintf("1|draw|%d|stands|-|0|-|", tc.row)}
			if got := w.verdicts(); !reflect.DeepEqual(got, want) {
				t.Errorf("the closed seat's held draw is judged %q, want %q", got, want)
			}
			if got := w.count(x); got != 30 {
				t.Errorf("Core counts X %d after the held draw, want 30", got)
			}
		})
	}
}
