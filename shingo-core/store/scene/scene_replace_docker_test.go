//go:build docker

package scene_test

import (
	"testing"

	"shingocore/internal/testdb"
	"shingocore/store/scene"
)

// ReplaceArea against a real Postgres: the swap is atomic, and a failure inside
// it leaves the previous scene intact. The scenesync fake models the rollback,
// which keeps the caller honest; only a real database shows the transaction is
// there, so a ReplaceArea run on the bare connection passes scenesync and
// fails here.

// TestReplaceArea_SwapsPointsAndEdgesTogether replaces a stored area's points
// and edges wholesale and reads back only the new set.
func TestReplaceArea_SwapsPointsAndEdgesTogether(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	// A scene that is already there.
	if err := scene.ReplaceArea(db.DB, "AREA-R1",
		[]*scene.Point{{AreaName: "AREA-R1", InstanceName: "old-pt", ClassName: "AP", PropertiesJSON: "{}"}},
		[]*scene.Edge{{AreaName: "AREA-R1", InstanceName: "old-edge", FromName: "A", ToName: "B"}},
	); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Replaced wholesale.
	if err := scene.ReplaceArea(db.DB, "AREA-R1",
		[]*scene.Point{{AreaName: "AREA-R1", InstanceName: "new-pt", ClassName: "AP", PropertiesJSON: "{}"}},
		[]*scene.Edge{{AreaName: "AREA-R1", InstanceName: "new-edge", FromName: "C", ToName: "D"}},
	); err != nil {
		t.Fatalf("replace: %v", err)
	}

	pts, err := scene.ListByArea(db.DB, "AREA-R1")
	if err != nil {
		t.Fatalf("list points: %v", err)
	}
	if len(pts) != 1 || pts[0].InstanceName != "new-pt" {
		t.Errorf("points = %+v, want exactly [new-pt] — the old set should be gone", pts)
	}

	edges, err := scene.ListEdges(db.DB)
	if err != nil {
		t.Fatalf("list edges: %v", err)
	}
	var got []string
	for _, e := range edges {
		if e.AreaName == "AREA-R1" {
			got = append(got, e.InstanceName)
		}
	}
	if len(got) != 1 || got[0] != "new-edge" {
		t.Errorf("edges = %v, want exactly [new-edge]", got)
	}
}

// TestReplaceArea_FailureLeavesThePreviousSceneIntact pins the rollback: the
// second point carries a properties_json the column cannot parse, so the DELETE
// and the first INSERT have run when the transaction aborts, and the area
// still holds what it held before rather than nothing or one row of two. A
// duplicate instance name would not fail it: both upserts are ON CONFLICT DO
// UPDATE, so a repeat is an update. An empty area is what the confidence
// roll-up reads as a zone's samples lost.
func TestReplaceArea_FailureLeavesThePreviousSceneIntact(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	if err := scene.ReplaceArea(db.DB, "AREA-R2",
		[]*scene.Point{
			{AreaName: "AREA-R2", InstanceName: "keep-1", ClassName: "AP", PropertiesJSON: "{}"},
			{AreaName: "AREA-R2", InstanceName: "keep-2", ClassName: "AP", PropertiesJSON: "{}"},
		},
		[]*scene.Edge{{AreaName: "AREA-R2", InstanceName: "keep-edge", FromName: "A", ToName: "B"}},
	); err != nil {
		t.Fatalf("seed: %v", err)
	}

	err := scene.ReplaceArea(db.DB, "AREA-R2",
		[]*scene.Point{
			{AreaName: "AREA-R2", InstanceName: "new-1", ClassName: "AP", PropertiesJSON: "{}"},
			{AreaName: "AREA-R2", InstanceName: "new-2", ClassName: "AP", PropertiesJSON: "not json"},
		},
		nil,
	)
	if err == nil {
		t.Fatal("expected the unparseable properties_json to fail the replace")
	}

	pts, lerr := scene.ListByArea(db.DB, "AREA-R2")
	if lerr != nil {
		t.Fatalf("list points: %v", lerr)
	}
	if len(pts) != 2 {
		t.Errorf("after a failed replace the area holds %d point(s), want the "+
			"original 2 — a committed DELETE with no matching INSERT is the gap "+
			"the roll-up reads as orphans: %+v", len(pts), pts)
	}

	edges, lerr := scene.ListEdges(db.DB)
	if lerr != nil {
		t.Fatalf("list edges: %v", lerr)
	}
	var kept int
	for _, e := range edges {
		if e.AreaName == "AREA-R2" {
			kept++
		}
	}
	if kept != 1 {
		t.Errorf("after a failed replace the area holds %d edge(s), want the original 1", kept)
	}
}

// TestReplaceArea_EmptyReplaceSweepsTheWholeArea: replacing with nothing is how
// the stale-area sweep retires an area RDS no longer reports, and it takes the
// same transaction, so points and edges go together.
func TestReplaceArea_EmptyReplaceSweepsTheWholeArea(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	if err := scene.ReplaceArea(db.DB, "AREA-R3",
		[]*scene.Point{{AreaName: "AREA-R3", InstanceName: "ghost-pt", ClassName: "AP", PropertiesJSON: "{}"}},
		[]*scene.Edge{{AreaName: "AREA-R3", InstanceName: "ghost-edge", FromName: "A", ToName: "B"}},
	); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := scene.ReplaceArea(db.DB, "AREA-R3", nil, nil); err != nil {
		t.Fatalf("sweep: %v", err)
	}

	pts, err := scene.ListByArea(db.DB, "AREA-R3")
	if err != nil {
		t.Fatalf("list points: %v", err)
	}
	if len(pts) != 0 {
		t.Errorf("points = %+v, want none", pts)
	}
	edges, err := scene.ListEdges(db.DB)
	if err != nil {
		t.Fatalf("list edges: %v", err)
	}
	for _, e := range edges {
		if e.AreaName == "AREA-R3" {
			t.Errorf("edge %q survived the sweep", e.InstanceName)
		}
	}
}
