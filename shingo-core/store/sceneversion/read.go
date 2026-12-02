package sceneversion

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"shingocore/scenemap"
)

// Read side: what the map page and the diff rail ask for. Every query here is
// temporal and none means "current" implicitly: a query against the current
// map would attribute one historical sample differently before and after an
// edit. Callers that want now pass now.

// AreaView is one declared area as of some instant.
type AreaView struct {
	ID      int64            `json:"id"`
	Name    string           `json:"area_name"`
	Class   string           `json:"class_name"`
	Polygon []scenemap.Point `json:"polygon"`
	// ReflectorCount is provenance, not a predictor: measured, the count in a
	// zone does not predict its no-estimate rate (the sign runs backwards), and
	// Class does. Render the class. It is here for "this declared reflector
	// zone contains zero reflectors".
	ReflectorCount int       `json:"reflector_count"`
	ValidFrom      time.Time `json:"valid_from"`
	// DiffID links this version to the edit that produced it, so the page can
	// go from a zone to "what else changed at the same time".
	DiffID int64 `json:"diff_id"`
}

// ReflectorView is one reflector as of some instant.
type ReflectorView struct {
	ID   int64   `json:"id"`
	Kind string  `json:"kind"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	// Width is null on some cylinders and stays null rather than 0.0, which
	// would claim a zero-width reflector nobody measured.
	Width     *float64  `json:"width"`
	ValidFrom time.Time `json:"valid_from"`
}

// AreasAt returns the areas in force at an instant.
func AreasAt(db *sql.DB, at time.Time) ([]AreaView, error) {
	rows, err := db.Query(
		`SELECT id, area_name, class_name, polygon, reflector_count, valid_from, diff_id
		   FROM scene_areas
		  WHERE valid_from <= $1 AND (valid_to IS NULL OR valid_to > $1)
		  ORDER BY area_name`, at)
	if err != nil {
		return nil, fmt.Errorf("sceneversion: areas at: %w", err)
	}
	defer rows.Close()
	out := []AreaView{}
	for rows.Next() {
		var a AreaView
		var poly []byte
		if err := rows.Scan(&a.ID, &a.Name, &a.Class, &poly, &a.ReflectorCount,
			&a.ValidFrom, &a.DiffID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(poly, &a.Polygon); err != nil {
			return nil, fmt.Errorf("sceneversion: decode polygon %s: %w", a.Name, err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ReflectorsAt returns the reflectors in force at an instant.
func ReflectorsAt(db *sql.DB, at time.Time) ([]ReflectorView, error) {
	rows, err := db.Query(
		`SELECT id, kind, x, y, width, valid_from FROM scene_reflectors
		  WHERE valid_from <= $1 AND (valid_to IS NULL OR valid_to > $1)
		  ORDER BY id`, at)
	if err != nil {
		return nil, fmt.Errorf("sceneversion: reflectors at: %w", err)
	}
	defer rows.Close()
	out := []ReflectorView{}
	for rows.Next() {
		var r ReflectorView
		if err := rows.Scan(&r.ID, &r.Kind, &r.X, &r.Y, &r.Width, &r.ValidFrom); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DiffView is one observed edit, for the change rail. It says what comparing
// two versions can know: no author and no reason, so not why a lane moved;
// naming the affected lanes (LanesChangedByDiffs) does the work.
type DiffView struct {
	ID     int64  `json:"id"`
	Source string `json:"source"`
	// ObservedAt is when the change was seen and PreviousSync when Core last
	// looked, so the window the edit fell in is explicit; two edits between
	// syncs are one row.
	ObservedAt   time.Time  `json:"observed_at"`
	PreviousSync *time.Time `json:"previous_sync"`
	Added        int        `json:"objects_added"`
	Changed      int        `json:"objects_changed"`
	Removed      int        `json:"objects_removed"`
	// MedianDelta and MaxDelta are what turn "something happened" into "what
	// kind of thing happened": thousands of objects at a median of 0.004 m is
	// a rescan, seventeen at 2.3 m is a re-route. Null when nothing had a
	// predecessor to be measured from.
	MedianDelta *float64 `json:"median_delta_m"`
	MaxDelta    *float64 `json:"max_delta_m"`
}

// RecentDiffs returns the change log, newest first: edits, not archives. A diff
// row with nothing added, changed or removed is the .smap path recording that
// the map's bytes changed while nothing the board shows moved (ApplyMapSnapshot
// commits its diff whatever moved; ApplyLaneDiff rolls back on that). The row
// is a legitimate archive, so the filter is here at the read, not the write.
func RecentDiffs(db *sql.DB, limit int) ([]DiffView, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := db.Query(
		`SELECT id, source, observed_at, previous_sync,
		        objects_added, objects_changed, objects_removed,
		        median_delta_m, max_delta_m
		   FROM scene_diffs
		  WHERE objects_added + objects_changed + objects_removed > 0
		  ORDER BY observed_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("sceneversion: recent diffs: %w", err)
	}
	defer rows.Close()
	out := []DiffView{}
	for rows.Next() {
		var d DiffView
		if err := rows.Scan(&d.ID, &d.Source, &d.ObservedAt, &d.PreviousSync,
			&d.Added, &d.Changed, &d.Removed, &d.MedianDelta, &d.MaxDelta); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// MapVersionState is what the map-sync gate needs to decide whether to fetch.
type MapVersionState struct {
	// MapMD5 is the robot-reported hash of the newest stored version of this
	// map. Empty when a version was archived without one.
	MapMD5 string
	// SyncedAt is when that version was first archived.
	SyncedAt time.Time
	// ConfirmedAt is when a fetch last found the robot's map identical to
	// this version (confirmed_at), or SyncedAt if none has. The daily floor is
	// measured from here, so a map whose hash never moves is re-read once a
	// day, not on every pass after the first day.
	ConfirmedAt time.Time
}

// LatestMapVersion returns the current version of one named map: its open row
// (superseded_at IS NULL), else the newest. A map edited back re-opens an older
// row (ApplyMapSnapshot), so "newest by synced_at" would name the version the
// robot has left. false means never fetched, not unchanged: a plant that has
// never pulled a map has no areas or reflectors. Keyed on the map name, which a
// robot reports it runs and #4011 is asked for; two maps at one plant are two
// version streams.
// PIN: TestMapSync_EditedBackMapIsFetchedOnce
func LatestMapVersion(db *sql.DB, mapName string) (MapVersionState, bool, error) {
	var st MapVersionState
	err := db.QueryRow(
		`SELECT map_md5, synced_at, COALESCE(confirmed_at, synced_at) FROM scene_map_versions
		  WHERE map_name = $1
		  ORDER BY (superseded_at IS NULL) DESC, synced_at DESC, id DESC LIMIT 1`, mapName).Scan(&st.MapMD5, &st.SyncedAt, &st.ConfirmedAt)
	if err == sql.ErrNoRows {
		return MapVersionState{}, false, nil
	}
	if err != nil {
		return MapVersionState{}, false, fmt.Errorf("sceneversion: latest map version: %w", err)
	}
	return st, true, nil
}

// LanesChangedByDiffs names the lanes each edit touched, for a whole page of
// diffs in one query (the localization board's change log). Every requested id
// gets an entry, and a diff that changed no lanes gets an empty slice, not nil:
// nil marshals to null and empty to [], and the board reads this as JSON.
func LanesChangedByDiffs(db *sql.DB, diffIDs []int64) (map[int64][]string, error) {
	out := make(map[int64][]string, len(diffIDs))
	if len(diffIDs) == 0 {
		return out, nil
	}
	ph := make([]string, len(diffIDs))
	args := make([]any, len(diffIDs))
	for i, id := range diffIDs {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
		out[id] = []string{}
	}
	rows, err := db.Query(
		`SELECT DISTINCT diff_id, lane FROM scene_lane_versions
		 WHERE diff_id IN (`+strings.Join(ph, ",")+`)
		 ORDER BY diff_id, lane`, args...)
	if err != nil {
		return nil, fmt.Errorf("sceneversion: lanes by diffs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var lane string
		if err := rows.Scan(&id, &lane); err != nil {
			return nil, err
		}
		out[id] = append(out[id], lane)
	}
	return out, rows.Err()
}

// LanesChangedIn names the lanes whose geometry changed inside [from, to): a
// version whose valid_from falls in the window, which leaves out every first
// version (it opens at beginningOfTime), so the board does not mark the whole
// plant changed. Keyed as the roll-up's composite key (area \x00 lane), so the
// caller joins against LaneWindows without re-deriving the separator.
func LanesChangedIn(db *sql.DB, from, to time.Time) (map[string]bool, error) {
	rows, err := db.Query(
		`SELECT DISTINCT area_name, lane FROM scene_lane_versions
		  WHERE valid_from >= $1 AND valid_from < $2
		    AND supersedes_id IS NOT NULL`, from, to)
	if err != nil {
		return nil, fmt.Errorf("sceneversion: lanes changed in window: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var area, lane string
		if err := rows.Scan(&area, &lane); err != nil {
			return nil, err
		}
		out[area+"\x00"+lane] = true
	}
	return out, rows.Err()
}

// LastChange is when a lane's geometry last changed, and by how far. A first
// version is not a change (it opens at beginningOfTime): a change supersedes
// something.
func LastChange(db *sql.DB, area, lane string) (at time.Time, deltaM *float64, ok bool, err error) {
	e := db.QueryRow(
		`SELECT valid_from, max_vertex_delta_m FROM scene_lane_versions
		  WHERE area_name=$1 AND lane=$2 AND supersedes_id IS NOT NULL
		  ORDER BY valid_from DESC LIMIT 1`, area, lane).Scan(&at, &deltaM)
	if e == sql.ErrNoRows {
		return time.Time{}, nil, false, nil
	}
	if e != nil {
		return time.Time{}, nil, false, fmt.Errorf("sceneversion: last change: %w", e)
	}
	return at, deltaM, true, nil
}
