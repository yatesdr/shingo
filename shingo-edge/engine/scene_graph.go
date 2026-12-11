package engine

import "shingo/protocol"

// scene_graph.go caches the vendor map's points from the node list, for the
// key-route validator. A key route is in the vendor's universe, where a plain
// waypoint is the primary use, and the synced node list holds only the points
// Shingo gives jobs to, so validating against the node list would refuse
// correct routes. The points are in memory only, replaced on every node-list
// reply; the drivable segments ride the same response, and only the geometry
// cache (scene_geometry.go) keeps them. An Edge that has not heard from Core
// answers "I don't know", which the validator takes as a warning, not a
// refusal (shingo-edge/domain/claim_validation.go, the key_route check).

// SetSceneGraph caches the scene points delivered by Core on each
// NodeListResponse. Called from ApplyNodeList (node_feed.go) on every reply.
func (e *Engine) SetSceneGraph(points []protocol.ScenePointInfo) {
	e.sceneGraphMu.Lock()
	e.scenePoints = points
	e.sceneGraphMu.Unlock()
}

// ScenePoints returns the cached map points.
func (e *Engine) ScenePoints() []protocol.ScenePointInfo {
	e.sceneGraphMu.RLock()
	defer e.sceneGraphMu.RUnlock()
	return e.scenePoints
}

// ScenePointNames is the cached map points as a name set, the shape key-route
// validation wants. Empty means "could not look", not "the map has no points"
// (the rule CoreNodes follows): a fresh Edge, a restart or a Kafka gap all give
// an empty set, and refusing a configuration write on it would block setup
// when someone is most likely doing it.
func (e *Engine) ScenePointNames() map[string]bool {
	pts := e.ScenePoints()
	if len(pts) == 0 {
		return nil
	}
	out := make(map[string]bool, len(pts))
	for _, p := range pts {
		if p.InstanceName != "" {
			out[p.InstanceName] = true
		}
	}
	return out
}
