//go:build docker

package sourceability_test

import (
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/sourceability"
)

// The two kinds of sample do not read each other's forecasts. A cell sample at
// a monitored binding's node, with its payload, meets the threshold arm's join
// key, and its number would be the wrong one rather than an extra one: a cell
// projects one node's staged bin over that node's rate, a loader the payload's
// in-loop total over the plant-wide rate.

// TestScoreTTE_CellSampleIsNotScoredAsALoaderForecast: a cell sample at NODE-K
// does not satisfy the threshold arm, so the episode is a blind spot, not
// scored against a projection never made about it (with no kind filter it
// would be).
func TestScoreTTE_CellSampleIsNotScoredAsALoaderForecast(t *testing.T) {
	db := testdb.Open(t)

	const node = "NODE-K"
	const payload = "BIN-K"

	// A cell sample that stands at the binding's node with the binding's
	// payload: a cell claim and a loader binding can name the same node.
	insertSample(t, db, scoreBase.Add(-30*time.Minute), "cell", "PRESS-K", node, payload, 1800.0)

	// A THRESHOLD episode at that node. Its forecast should be a loader sample,
	// and there is none — so it is a blind spot, and saying so is the honest
	// answer.
	insertEpisode(t, db, "88888888-8888-8888-8888-888888888888",
		"thr|"+node+"|"+payload, "threshold", "PRESS-K", node, payload,
		scoreBase, "autoreorder")

	scores, err := sourceability.ScoreTTE(db.DB, scoreBase.Add(-24*time.Hour))
	testutil.MustNoErr(t, err, "ScoreTTE")

	s := scoreFor(t, scores, "thr|"+node+"|"+payload)
	if s.HasSample {
		t.Errorf("a CELL sample was scored as the loader's forecast (error %v) — "+
			"one node's staged bin read as the payload's whole in-loop total: %+v",
			s.ErrorSeconds, s)
	}
}

// TestScoreTTE_LoaderSampleIsNotScoredAsACellForecast is the same guard from
// the other side: the cell arm must not pick up a threshold row either. The
// pair is what makes the filter a partition rather than one-way filtering.
func TestScoreTTE_LoaderSampleIsNotScoredAsACellForecast(t *testing.T) {
	db := testdb.Open(t)

	const payload = "BIN-L"

	// A loader sample carries no process (LoaderSample leaves it empty), so the
	// cell arm's join on process_id would not reach it anyway. This fixture
	// writes one WITH a process to prove the kind filter is what refuses it,
	// not the empty string — otherwise the guard would pass for a reason that
	// disappears the moment anything stamps a process on a loader row.
	insertSample(t, db, scoreBase.Add(-30*time.Minute), "threshold", "PRESS-L", "NODE-L", payload, 1800.0)

	insertEpisode(t, db, "99999999-9999-9999-9999-999999999999",
		"cell|PRESS-L|"+payload+"|consume", "cell", "PRESS-L", "", payload,
		scoreBase, "operator")

	scores, err := sourceability.ScoreTTE(db.DB, scoreBase.Add(-24*time.Hour))
	testutil.MustNoErr(t, err, "ScoreTTE")

	s := scoreFor(t, scores, "cell|PRESS-L|"+payload+"|consume")
	if s.HasSample {
		t.Errorf("a THRESHOLD sample was scored as the cell's forecast: %+v", s)
	}
}
