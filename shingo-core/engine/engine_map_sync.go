package engine

import (
	"time"

	"shingocore/fleet"
	"shingocore/scenemap"
	"shingocore/store/sceneversion"
)

// Map sync (robot .smap to DB), and the scene gate beside it: the loop that
// decides when the map client, parser, versioner and store run. Two transports,
// two gates, one loop:
//
//	areas + reflectors   the robot's own .smap, gated by current_map_md5
//	lanes                RDS /scene, gated by scene_md5
//
// Both hashes arrive on the /robotsStatus poll Core already makes, so neither
// gate costs a request. A daily floor sits under both: a gate that fires only
// on change cannot tell a stable map from a hash that stopped arriving, and
// the writer is idempotent, so the floor costs a transfer and no diff row.

const (
	// mapSyncInterval is how often the GATE is evaluated, not how often a map
	// is fetched. Evaluating it is a cache read and one indexed row; the fetch
	// behind it runs only when a hash moved or the floor elapsed.
	mapSyncInterval = 5 * time.Minute

	// mapSyncFloor is the backstop re-read. See the header: without it, a
	// stopped hash and a stable plant are the same observation.
	mapSyncFloor = 24 * time.Hour

	// sceneSyncFloor is the same backstop for the lane network. SceneSync
	// already runs on fleet reconnect, which is frequent at these plants —
	// this covers a Core that stays up for days.
	sceneSyncFloor = 24 * time.Hour
)

// mapSyncLoop evaluates both gates on a slow ticker.
func (e *Engine) mapSyncLoop() {
	ticker := time.NewTicker(mapSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopChan:
			return
		case <-ticker.C:
			if !e.fleetConnected.Load() {
				continue
			}
			e.mapSyncPass(time.Now())
			e.sceneSyncPass(time.Now())
		}
	}
}

// fleetMap is the map the fleet is agreed on, and who can serve it.
type fleetMap struct {
	name string
	md5  string
	// vehicle is a robot currently running this map — the one #4011 is asked.
	vehicle string
	// minority counts robots on some other map: connected, and held
	// undispatchable by RDS.
	minority int
}

// majorityMap picks the map most of the fleet is running. One map, by schema:
// scene_areas carries no map name (one open version per area_name, by a
// partial unique index), so two maps synced into it would close each other's
// areas and fill the diff log with edits nobody made. A robot on a minority
// map is counted and logged, and the roll-up quarantines its samples by the
// same majority rule (FleetMapMode).
// PIN: TestMajorityMap_PicksTheMapMostOfTheFleetIsOn
func majorityMap(robots []fleet.RobotStatus) (fleetMap, bool) {
	type tally struct {
		n       int
		md5     string
		vehicle string
	}
	counts := map[string]*tally{}
	for _, r := range robots {
		// A robot with no map hash cannot vote: an empty hash is "we did not
		// collect it", not agreement with whatever the others report.
		if r.VehicleID == "" || r.CurrentMap == "" || r.MapMD5 == "" {
			continue
		}
		// A disconnected robot still reports its last map and cannot serve
		// it: RDS keeps publishing cached basic_info, and a proxied map ask
		// times out into a success envelope with no map. It is excluded from
		// the vote too: its hash is a memory of whenever it dropped.
		// PIN: TestMajorityMap_SkipsDisconnectedRobots
		if !r.Connected {
			continue
		}
		t := counts[r.CurrentMap]
		if t == nil {
			t = &tally{}
			counts[r.CurrentMap] = t
		}
		t.n++
		if t.vehicle == "" {
			t.vehicle = r.VehicleID
			t.md5 = r.MapMD5
		}
	}
	var best fleetMap
	var bestN int
	total := 0
	for name, t := range counts {
		total += t.n
		// Ties broken by name so a fleet split evenly between two maps picks
		// the same one on every pass. A gate that alternated would rewrite the
		// whole area set twice a day and call each rewrite an edit.
		if t.n > bestN || (t.n == bestN && name < best.name) {
			bestN = t.n
			best = fleetMap{name: name, md5: t.md5, vehicle: t.vehicle}
		}
	}
	if bestN == 0 {
		return fleetMap{}, false
	}
	best.minority = total - bestN
	return best, true
}

// mapFetchReason decides whether to pull the map, and says which of the three
// reasons fired, because they are different facts: "never fetched" and
// "unchanged" produce the same empty diff log, and a plant with no areas would
// look stable unless the reason is carried; the daily floor tells a hash that
// stopped arriving from a map that stopped changing. Pure, so it is tested
// without a database or a robot.
// PIN: TestMapFetchReason
func mapFetchReason(prev sceneversion.MapVersionState, found bool, wireMD5 string, now time.Time) (string, bool) {
	switch {
	case !found:
		return "no version archived yet", true
	case prev.MapMD5 != wireMD5:
		return "map hash moved", true
	case now.Sub(lastSeen(prev)) >= mapSyncFloor:
		return "daily floor", true
	default:
		return "", false
	}
}

// lastSeen is when the current version was last known to be what the robot
// runs: archived, or confirmed identical by a later fetch. The floor is
// measured from it, so a stable map is fetched once per floor, not every pass.
// PIN: TestMapSync_StableMapIsFetchedOncePerFloor
func lastSeen(prev sceneversion.MapVersionState) time.Time {
	if prev.ConfirmedAt.After(prev.SyncedAt) {
		return prev.ConfirmedAt
	}
	return prev.SyncedAt
}

// mapSyncPass fetches the fleet's map when its hash has moved, or when the
// daily floor has elapsed.
func (e *Engine) mapSyncPass(now time.Time) {
	dl, ok := e.fleet.(fleet.RobotMapDownloader)
	if !ok {
		return // a backend that cannot serve a map has no areas to sync
	}

	fm, ok := majorityMap(e.GetAllCachedRobots())
	if !ok {
		return // nothing has reported a map hash yet
	}
	if fm.minority > 0 {
		e.logFn("engine: map sync: %d robot(s) are not on %s — their samples are "+
			"quarantined by the roll-up and their map is not archived",
			fm.minority, fm.name)
	}

	prev, found, err := e.db.LatestMapVersion(fm.name)
	if err != nil {
		e.logFn("engine: map sync: read latest version of %s: %v", fm.name, err)
		return
	}

	reason, fetch := mapFetchReason(prev, found, fm.md5, now)
	if !fetch {
		return
	}

	raw, err := dl.DownloadRobotMap(fm.vehicle, fm.name)
	if err != nil {
		e.noteMapSyncFailure(fm.name, reason, err)
		return
	}
	parsed, err := scenemap.Parse(raw)
	if err != nil {
		// Stop here: ApplyMapSnapshot refuses a nil parse, so the call could
		// only return a second error.
		e.noteMapSyncFailure(fm.name, reason, err)
		return
	}

	var previousSync *time.Time
	if found {
		at := prev.SyncedAt
		previousSync = &at
	}

	res, err := e.db.ApplyMapSnapshot(sceneversion.MapSnapshot{
		MapName:     fm.name,
		MapMD5:      fm.md5,
		SourceRobot: fm.vehicle,
		Raw:         raw,
		Parsed:      parsed,
		ObservedAt:  now,
	}, previousSync)
	if err != nil {
		e.noteMapSyncFailure(fm.name, reason, err)
		return
	}
	e.clearMapSyncFailure()
	if res.Unchanged {
		// The floor fired and the content was identical. Worth one line,
		// because it is the difference between "stable" and "stopped".
		e.logFn("engine: map sync: %s unchanged (%s)", fm.name, reason)
		return
	}
	e.logFn("engine: map sync: %s (%s) — %s", fm.name, reason, res.String())
	if res.EmptyReflectorAreas > 0 {
		e.logFn("engine: map sync: %d declared reflector zone(s) in %s contain no "+
			"reflectors at all — localization cannot work inside them",
			res.EmptyReflectorAreas, fm.name)
	}
}

// sceneSyncPass runs SceneSync when the RDS scene hash has moved, or when the
// daily floor has elapsed: scene_md5 makes the sync edit-shaped, where fleet
// reconnect alone is restart-shaped. An unchanged scene writes nothing:
// ApplyLaneDiff rolls its transaction back when nothing moved.
func (e *Engine) sceneSyncPass(now time.Time) {
	p, ok := e.fleet.(fleet.SceneStateProvider)
	if !ok {
		return
	}
	state, seen := p.GetSceneState()
	if !seen {
		return // never polled; an empty hash here is not "no scene"
	}

	e.sceneGateMu.Lock()
	lastHash := e.lastSceneHash
	lastAt := e.lastSceneSync
	e.sceneGateMu.Unlock()

	var reason string
	switch {
	case lastAt == nil:
		reason = "no sync since boot"
	case state.SceneMD5 != "" && state.SceneMD5 != lastHash:
		reason = "scene hash moved"
	case now.Sub(*lastAt) >= sceneSyncFloor:
		reason = "daily floor"
	default:
		return
	}

	// SceneSync computes the gate itself and records lastSceneSync; this only
	// decides whether to call it. Recording the hash we acted on is what stops
	// the next tick firing on the same edit.
	if _, _, _, err := e.SceneSync(); err != nil {
		e.noteSceneSyncFailure(reason, err)
		return
	}
	e.clearSceneSyncFailure()
	e.sceneGateMu.Lock()
	e.lastSceneHash = state.SceneMD5
	e.sceneGateMu.Unlock()
	e.logFn("engine: scene sync (%s) complete", reason)
}

// Failure reporting that does not train people to ignore the log. The gate
// re-evaluates on a timer, so a persistent failure would print identically
// every pass, and a signal always present carries no information. A repeat of
// the same failure is counted, not reprinted: the first logs in full, then an
// escalating summary at exponentially spaced repeats; a different failure
// resets it, because it is news.
const mapSyncFailureFirstQuiet = 4

func (e *Engine) noteMapSyncFailure(mapName, reason string, err error) {
	key := mapName + " | " + err.Error()
	e.sceneGateMu.Lock()
	if key != e.mapSyncFailKey {
		e.mapSyncFailKey, e.mapSyncFailN = key, 0
	}
	e.mapSyncFailN++
	n := e.mapSyncFailN
	e.sceneGateMu.Unlock()

	// 1, then 4, 16, 64, 256... Roughly: immediately, then ~20 min, ~1 h,
	// ~5 h, ~21 h. A stuck plant says so once a day rather than 288 times,
	// and the count makes the duration legible in the one line that prints.
	if n > 1 && n%mapSyncFailureFirstQuiet != 0 {
		return
	}
	if n == 1 {
		e.logFn("engine: map sync: %s (%s): %v", mapName, reason, err)
		return
	}
	e.logFn("engine: map sync: %s STILL failing after %d attempts (%s): %v",
		mapName, n, reason, err)
}

// clearMapSyncFailure is called on any successful sync, so recovery is a
// visible transition rather than a silence that means either "fixed" or
// "still broken, throttled".
func (e *Engine) clearMapSyncFailure() {
	e.sceneGateMu.Lock()
	wasFailing := e.mapSyncFailN > 0
	e.mapSyncFailKey, e.mapSyncFailN = "", 0
	e.sceneGateMu.Unlock()
	if wasFailing {
		e.logFn("engine: map sync: recovered")
	}
}

// noteSceneSyncFailure / clearSceneSyncFailure are the same throttle for the
// scene half. scene_points holds the station alias a bin placement resolves
// through, so this line is that table's freshness signal.
func (e *Engine) noteSceneSyncFailure(reason string, err error) {
	key := err.Error()
	e.sceneGateMu.Lock()
	if key != e.sceneSyncFailKey {
		e.sceneSyncFailKey, e.sceneSyncFailN = key, 0
	}
	e.sceneSyncFailN++
	n := e.sceneSyncFailN
	e.sceneGateMu.Unlock()

	if n > 1 && n%mapSyncFailureFirstQuiet != 0 {
		return
	}
	if n == 1 {
		e.logFn("engine: scene sync (%s): %v", reason, err)
		return
	}
	e.logFn("engine: scene sync STILL failing after %d attempts (%s): %v", n, reason, err)
}

func (e *Engine) clearSceneSyncFailure() {
	e.sceneGateMu.Lock()
	wasFailing := e.sceneSyncFailN > 0
	e.sceneSyncFailKey, e.sceneSyncFailN = "", 0
	e.sceneGateMu.Unlock()
	if wasFailing {
		e.logFn("engine: scene sync: recovered")
	}
}
