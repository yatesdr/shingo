//go:build docker

package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/store/stationlog"
)

// TestGap_AReleasedBinsCountsAgreeThroughItsNextLoad: X leaves the seat by a
// RELEASE taken at its log row, empty or with 30 left, and two strokes of 2
// are made before the next bin. The strokes reach Core before the release or
// after it, with the count's effects beside them. X's stored count and its
// folded count are both the release's less 4; it is on the doubt list only
// where it still holds its part and is below zero, and never as counts that
// differ; the negative crossing is recorded once. Loaded again, X counts what
// it was loaded with, both ways, and the strokes after that are not its; the
// doubt list names it only as any load nobody has confirmed.
func TestGap_AReleasedBinsCountsAgreeThroughItsNextLoad(t *testing.T) {
	t.Parallel()
	for i, c := range []struct {
		released int
		late     bool
		doubt    []string
	}{
		{0, false, []string{}}, {0, true, []string{}},
		{3, false, []string{"GAP-X below_zero 0"}}, {30, false, []string{}}, {30, true, []string{}},
	} {
		when := fmt.Sprintf("released at %d, the release after the strokes %t", c.released, c.late)
		l := newCatchUpLine(t, fmt.Sprintf("edge-gap-service-%d.line", i))
		manifest := NewBinManifestService(l.db, EpochAnnounce{})
		effects := NewInventoryDeltaService(l.db, manifest)
		ship := func(rows ...any) {
			t.Helper()
			p := protocol.LogPage{Era: 1, First: l.next}
			for r := 0; r < len(rows); r += 2 {
				body, err := json.Marshal(rows[r+1])
				testutil.MustNoErr(t, err, "a row body")
				row, err := json.Marshal(protocol.LogRow{ID: l.next, Kind: rows[r].(string), Body: body})
				testutil.MustNoErr(t, err, "a row")
				p.Rows = append(p.Rows, row)
				l.next++
			}
			page := stationlog.DecodePage(l.station, p)
			page.Effects, page.Persons, page.Absorbed = effects, DeclarePersonsCountTx, RecordCatchUpAbsorbedTx
			res, err := l.db.ApplyLogPage(page, nil)
			testutil.MustNoErr(t, err, "apply the page")
			if res.Outcome != stationlog.Stored {
				t.Fatalf("%s: %+v, want stored", when, res)
			}
		}
		counts := func() [2]int {
			t.Helper()
			var stored int
			testutil.MustNoErr(t, l.db.QueryRow(`SELECT uop_remaining FROM bins WHERE label = 'GAP-X'`).Scan(&stored), "X")
			var id int64
			testutil.MustNoErr(t, l.db.QueryRow(`SELECT id FROM bins WHERE label = 'GAP-X'`).Scan(&id), "X")
			f, err := stationlog.Fold(l.db.DB, id)
			testutil.MustNoErr(t, err, "fold X")
			return [2]int{stored, f.Count}
		}
		x := l.cart("GAP-X", 40)
		l.arrive(100, x, "arrival")
		l.told(100, x)
		releaseRow := l.next
		release := func() {
			t.Helper()
			order := createTestOrder(t, l.db, l.seat)
			claimBinForTest(t, l.db, x, order.ID)
			kind := protocol.DispositionReleasePartial
			if c.released == 0 {
				kind = protocol.DispositionReleaseEmpty
			}
			testutil.MustNoErr(t, manifest.SyncOrClearForReleasedFenced(x, order.ID, &c.released, kind, "operator",
				&ReleaseFence{Station: l.station, Log: &LogAnchor{Station: l.station, Era: 1, ID: releaseRow}}), "the release")
		}
		if !c.late {
			release()
		}
		l.leave(101, x, "lift")
		in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume, Pack: 2000},
			Part: "P-CU", Parts: 2}
		stroke := map[string]any{"seat": 11, "node": "CU-SEAT", "rule": protocol.CountRuleVersion, "in": in,
			"out": protocol.Stroke(in), "cart": 0, "told": 101}
		ship(stationlog.KindRelease, map[string]any{"seat": 11, "node": "CU-SEAT", "cart": x, "count": c.released},
			stationlog.KindTold, map[string]any{"word": "pickup", "node": "CU-SEAT", "stamp": 101, "cart": 0},
			stationlog.KindDraw, stroke, stationlog.KindDraw, stroke)
		if c.late {
			release()
		}
		left := c.released - 4
		if got, want := counts(), [2]int{left, left}; got != want {
			t.Errorf("%s: X counts %v stored and folded, want %v", when, got, want)
		}
		if got := l.doubt(x); !slices.Equal(got, c.doubt) {
			t.Errorf("%s: the doubt list names %q, want %q", when, got, c.doubt)
		}
		var crossings int
		testutil.MustNoErr(t, l.db.QueryRow(`SELECT count(*) FROM bin_uop_exception WHERE bin_id = $1
			AND kind = 'negative_crossing'`, x).Scan(&crossings), "X's crossings")
		if want := map[bool]int{true: 1, false: 0}[left < 0 && !c.late]; crossings != want {
			t.Errorf("%s: %d negative crossings recorded, want %d", when, crossings, want)
		}
		_, err := l.db.Exec(`UPDATE bins SET claimed_by = NULL WHERE id = $1`, x)
		testutil.MustNoErr(t, err, "let the order go")
		_, err = manifest.SetForProduction(x, `{"items":[]}`, "P-CU", 500, protocol.DeclaredByPerson)
		testutil.MustNoErr(t, err, "load X again")
		ship(stationlog.KindDraw, stroke)
		if got, want := counts(), [2]int{500, 500}; got != want {
			t.Errorf("%s, loaded again: X counts %v stored and folded, want %v", when, got, want)
		}
		if got, want := l.doubt(x), []string{"GAP-X unconfirmed 0"}; !slices.Equal(got, want) {
			t.Errorf("%s, loaded again: the doubt list names %q, want %q", when, got, want)
		}
	}
}
