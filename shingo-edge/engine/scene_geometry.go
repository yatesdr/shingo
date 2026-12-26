package engine

import (
	"log"

	"shingo/protocol"
	"shingoedge/domain"
)

// scene_geometry.go caches the vendor map's geometry for the station's cell
// picture and, by its points' names, for the key-route validator
// (ScenePointNames). The geometry is the bulk of the message: Core sends it
// only when the Edge's copy is stale, and the hot copy is replaced only by a
// complete response (domain.NewSceneGeometry). It is kept in tables of its own.
// Its revision is what the heartbeat's node-list request quotes
// (SceneRevision), so Core can leave the geometry off.

// SetSceneGeometry offers one node-list response to the geometry cache
// (ApplyNodeList). A complete response (a revision, every point
// placed, every edge with its endpoints) replaces the hot copy; anything less
// (the name-only response a matching revision produces, a half-read scene with
// no revision) leaves it as it was. protocol.SceneRevisionNone is the revision
// with nothing to place (Core has no scene this Edge can cache): the geometry
// is cleared and that revision held, on disk as well, so the heartbeat quotes
// it back and the scene feed converges rather than Core resending to an Edge
// quoting the old map.
func (e *Engine) SetSceneGeometry(revision string, points []protocol.ScenePointInfo, edges []protocol.SceneEdgeInfo) {
	if revision == protocol.SceneRevisionNone {
		e.holdNoScene()
		return
	}
	g, err := domain.NewSceneGeometry(revision, points, edges)
	if err != nil {
		// The ordinary case is a matching revision (names only), which is not
		// worth a log line; a response WITH a revision that still fails the
		// completeness check is something Core did wrong.
		if revision != "" {
			log.Printf("scene geometry: response at revision %s not cached: %v", revision, err)
		}
		return
	}
	// Disk first, then the hot copy, so a write that fails leaves both halves
	// on the previous scene — the hot copy should not be ahead of what a
	// restart would load, or the revision quoted after the restart would be
	// older than the picture the operator was just looking at.
	if e.db != nil {
		if err := e.db.ReplaceSceneGeometry(g); err != nil {
			log.Printf("scene geometry: revision %s not cached: %v", g.Revision, err)
			return
		}
	}
	e.sceneGeometryMu.Lock()
	e.sceneGeometry = g
	e.sceneGeometryMu.Unlock()
	e.bumpPlantGeneration()
	log.Printf("scene geometry: cached revision %s (%d points, %d edges)", g.Revision, len(g.Points), len(g.Edges))
}

// holdNoScene clears the geometry and holds SceneRevisionNone. Once held, a
// repeat changes nothing: no write, no generation bump.
func (e *Engine) holdNoScene() {
	if e.SceneRevision() == protocol.SceneRevisionNone {
		return
	}
	g := &domain.SceneGeometry{Revision: protocol.SceneRevisionNone, Points: map[string]domain.ScenePointGeom{}}
	if e.db != nil {
		if err := e.db.ReplaceSceneGeometry(g); err != nil {
			log.Printf("scene geometry: no scene on Core, not recorded: %v", err)
			return
		}
	}
	e.sceneGeometryMu.Lock()
	e.sceneGeometry = g
	e.sceneGeometryMu.Unlock()
	e.bumpPlantGeneration()
	log.Printf("scene geometry: Core holds no scene — geometry cleared")
}

// loadSceneGeometry fills the hot copy from the store at boot, so the first
// node-list request already quotes the revision held and the picture is
// drawn before Core has answered anything. A read failure logs and leaves
// the copy empty — the next full sync repairs it — rather than refusing to
// start over a picture.
func (e *Engine) loadSceneGeometry() {
	if e.db == nil {
		return
	}
	g, err := e.db.LoadSceneGeometry()
	if err != nil {
		log.Printf("scene geometry: load at boot failed: %v", err)
		return
	}
	if g == nil {
		return
	}
	e.sceneGeometryMu.Lock()
	e.sceneGeometry = g
	e.sceneGeometryMu.Unlock()
	e.bumpPlantGeneration()
	log.Printf("scene geometry: loaded revision %s from the cache (%d points, %d edges)", g.Revision, len(g.Points), len(g.Edges))
}

// SceneGeometry returns the hot copy, or nil before the first complete
// response and while Core has no scene. Callers should read nil as "draw the
// schematic", not as "the plant has no map".
func (e *Engine) SceneGeometry() *domain.SceneGeometry {
	e.sceneGeometryMu.RLock()
	defer e.sceneGeometryMu.RUnlock()
	if e.sceneGeometry != nil && e.sceneGeometry.Revision == protocol.SceneRevisionNone {
		return nil
	}
	return e.sceneGeometry
}

// ScenePointNames is the held map's points as a name set, the shape key-route
// validation wants. A key route is in the vendor's universe, where a plain
// waypoint is the primary use, and the node list holds only the points Shingo
// gives jobs to. nil means "could not look", not "the map has no points": an
// Edge Core has never sent a map takes a route with a warning, as refusing one
// would block setup when someone is most likely doing it.
// PIN: TestScenePointNames_AreTheHeldMaps
func (e *Engine) ScenePointNames() map[string]bool {
	g := e.SceneGeometry()
	if g == nil {
		return nil
	}
	names := make(map[string]bool, len(g.Points))
	for name := range g.Points {
		names[name] = true
	}
	return names
}

// SceneRevision is what the heartbeater sends on every node-list request:
// the revision held — SceneRevisionNone when Core has no scene — or "" when
// nothing is, which Core reads as "send everything".
func (e *Engine) SceneRevision() string {
	e.sceneGeometryMu.RLock()
	defer e.sceneGeometryMu.RUnlock()
	if e.sceneGeometry != nil {
		return e.sceneGeometry.Revision
	}
	return ""
}

// PlantGeneration is how a station poll tells that the cell picture's two
// plant-side inputs have moved (the scene geometry above and the NGRP
// membership SetCoreNodes retains) without reading either. One counter serves
// both because one event replaces both: a node-list response carries the node
// set and, when the Edge's revision is stale, the scene. It is seeded from the
// clock at boot, as store/processes.NodeGeneration is, so a restart cannot
// hand a browser a version it has already seen.
func (e *Engine) PlantGeneration() uint64 { return e.plantGeneration.Load() }

func (e *Engine) bumpPlantGeneration() { e.plantGeneration.Add(1) }
