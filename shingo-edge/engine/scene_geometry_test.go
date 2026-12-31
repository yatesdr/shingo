package engine

import (
	"reflect"
	"testing"

	"shingo/protocol"
)

func completeScene() ([]protocol.ScenePointInfo, []protocol.SceneEdgeInfo) {
	points := []protocol.ScenePointInfo{
		{InstanceName: "PLN_01", ClassName: "GeneralLocation", PosX: new(-16.929), PosY: new(59.549), Dir: new(float64(0))},
		{InstanceName: "AP143", ClassName: "ActionPoint", PosX: new(-17.554), PosY: new(59.061), Dir: new(float64(0))},
	}
	edges := []protocol.SceneEdgeInfo{
		{From: "AP143", To: "LM119", FromX: new(-17.554), FromY: new(59.061), ToX: new(-17.5), ToY: new(float64(58))},
	}
	return points, edges
}

// TestSceneGeometry_HotCopyFollowsTheCompleteOrNothingRule pins the engine's
// in-memory copy: a complete response replaces it and sets the revision the
// heartbeater will quote; a name-only or partial response leaves both alone.
func TestSceneGeometry_HotCopyFollowsTheCompleteOrNothingRule(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	e.link = newCoreLink(e)
	e.copies = newCoreCopies(e, "")
	if e.SceneRevision() != "" || e.SceneGeometry() != nil {
		t.Fatal("a fresh engine must hold no revision and no geometry")
	}

	pts, eds := completeScene()
	e.SetSceneGeometry("rev-1", pts, eds)
	if got := e.SceneRevision(); got != "rev-1" {
		t.Fatalf("revision after a complete response = %q, want rev-1", got)
	}
	g := e.SceneGeometry()
	if g == nil || g.Points["PLN_01"].X != -16.929 {
		t.Fatalf("geometry not cached: %+v", g)
	}

	// The next sync matched: names only, same revision. Nothing moves.
	e.SetSceneGeometry("rev-1",
		[]protocol.ScenePointInfo{{InstanceName: "PLN_01", ClassName: "GeneralLocation"}, {InstanceName: "AP143", ClassName: "ActionPoint"}},
		[]protocol.SceneEdgeInfo{{From: "AP143", To: "LM119"}})
	if e.SceneRevision() != "rev-1" || e.SceneGeometry().Points["PLN_01"].X != -16.929 {
		t.Error("a name-only response disturbed the cached geometry")
	}

	// A half-read scene on Core: geometry on the points, nothing for edges,
	// and no revision. The cache must not take it.
	e.SetSceneGeometry("", pts, nil)
	if e.SceneRevision() != "rev-1" || len(e.SceneGeometry().Edges) != 1 {
		t.Error("a partial response replaced the cache")
	}

	// A genuinely new scene replaces everything, including the revision.
	pts2, eds2 := completeScene()
	pts2[0].PosX = new(-16.5)
	e.SetSceneGeometry("rev-2", pts2, eds2)
	if e.SceneRevision() != "rev-2" || e.SceneGeometry().Points["PLN_01"].X != -16.5 {
		t.Errorf("a new complete response did not replace the cache: rev=%q pts=%+v", e.SceneRevision(), e.SceneGeometry().Points)
	}
}

// TestScenePointNames_AreTheHeldMaps: a key route is checked against the points
// of the map held, a plain waypoint among them. With no map the set is nil,
// "could not look": an empty one would refuse every key route. A reply that
// brings the names alone changes none, and a restart has them before Core is
// heard.
func TestScenePointNames_AreTheHeldMaps(t *testing.T) {
	t.Parallel()
	first := testEngine(t, testEngineDB(t))
	if got := first.ScenePointNames(); got != nil {
		t.Errorf("with no map held the points are %v, want nil", got)
	}
	pts, eds := completeScene()
	pts = append(pts, protocol.ScenePointInfo{InstanceName: "LM119", ClassName: "LocationMark", PosX: new(-17.5), PosY: new(float64(58))},
		protocol.ScenePointInfo{ClassName: "LocationMark", PosX: new(float64(1)), PosY: new(float64(1))})
	first.ApplyNodeList(&protocol.NodeListResponse{Digest: "n1", ScenePoints: pts, SceneEdges: eds, SceneRevision: "rev-1"})
	want := map[string]bool{"PLN_01": true, "AP143": true, "LM119": true}
	if got := first.ScenePointNames(); !reflect.DeepEqual(got, want) {
		t.Errorf("the points of a map = %v, want %v", got, want)
	}
	np, ne := namesOnly()
	first.ApplyNodeList(&protocol.NodeListResponse{Digest: "n1", ScenePoints: np, SceneEdges: ne, SceneRevision: "rev-1"})
	if got := first.ScenePointNames(); !reflect.DeepEqual(got, want) {
		t.Errorf("after a reply with the names alone the points are %v, want %v", got, want)
	}

	eng := restartedEdge(t, first)
	eng.loadSceneGeometry()
	if got := eng.ScenePointNames(); !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart the points are %v, want %v", got, want)
	}
}
