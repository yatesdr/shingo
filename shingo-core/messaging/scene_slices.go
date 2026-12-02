package messaging

import (
	"log"

	"shingo/protocol"
	"shingocore/store/scene"
)

// sceneSlices reads the vendor scene and projects it for one Edge's node list:
// every name every time (the key-route validator and the guards that read
// absence need the whole name set), the geometry only when the Edge's revision
// is not this one (nothing cached, a stale cache and an older binary look the
// same), and the revision the rows were cut at. A failed read keeps the node
// list and mints no revision, as the Edge replaces its durable cache only on a
// complete response with one; the names it could read still go, with no
// geometry. One row per name: instance names are unique per area, so the first
// row in (area, class, name) order wins; edges likewise, by endpoints.
// PIN: TestNodeListResponse_SceneGeometryFollowsTheRevision, TestNodeListResponse_SceneReadFailureKeepsTheNodeList
func (s *CoreDataService) sceneSlices(edgeRevision, station string) ([]protocol.ScenePointInfo, []protocol.SceneEdgeInfo, string) {
	points, perr := s.db.ListScenePoints()
	if perr != nil {
		log.Printf("core_handler: list scene points for %s: %v", station, perr)
	}
	edges, eerr := s.db.ListSceneEdges()
	if eerr != nil {
		log.Printf("core_handler: list scene edges for %s: %v", station, eerr)
	}
	var revision string
	if perr == nil && eerr == nil {
		revision = scene.Revision(points, edges)
	}
	withGeometry := revision != "" && edgeRevision != revision
	return projectScenePoints(points, withGeometry), projectSceneEdges(edges, withGeometry), revision
}

func projectScenePoints(points []*scene.Point, withGeometry bool) []protocol.ScenePointInfo {
	var out []protocol.ScenePointInfo
	seen := make(map[string]bool, len(points))
	for _, p := range points {
		if p.InstanceName == "" || seen[p.InstanceName] {
			continue
		}
		seen[p.InstanceName] = true
		info := protocol.ScenePointInfo{InstanceName: p.InstanceName, ClassName: p.ClassName}
		if withGeometry {
			x, y, d := p.PosX, p.PosY, p.Dir
			info.PosX, info.PosY, info.Dir = &x, &y, &d
		}
		out = append(out, info)
	}
	return out
}

// projectSceneEdges carries the handles all four or none: a NULL column is nil
// on the wire, and a partial pair describes no cubic (domain.SceneEdge.Curved)
// and goes across as the chord rather than with three numbers and an invented
// fourth.
func projectSceneEdges(edges []*scene.Edge, withGeometry bool) []protocol.SceneEdgeInfo {
	var out []protocol.SceneEdgeInfo
	seen := make(map[[2]string]bool, len(edges))
	for _, e := range edges {
		if e.FromName == "" || e.ToName == "" {
			continue
		}
		key := [2]string{e.FromName, e.ToName}
		if seen[key] {
			continue
		}
		seen[key] = true
		info := protocol.SceneEdgeInfo{From: e.FromName, To: e.ToName}
		if withGeometry {
			fx, fy, tx, ty := e.FromX, e.FromY, e.ToX, e.ToY
			info.FromX, info.FromY, info.ToX, info.ToY = &fx, &fy, &tx, &ty
			if e.Curved() {
				c1x, c1y, c2x, c2y := *e.Ctrl1X, *e.Ctrl1Y, *e.Ctrl2X, *e.Ctrl2Y
				info.Ctrl1X, info.Ctrl1Y, info.Ctrl2X, info.Ctrl2Y = &c1x, &c1y, &c2x, &c2y
			}
		}
		out = append(out, info)
	}
	return out
}
