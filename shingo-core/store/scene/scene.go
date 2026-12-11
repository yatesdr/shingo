// Package scene holds Core's copy of the fleet's scene: scene_points (bin
// locations and advanced points) and scene_edges (drivable path segments),
// written by scene sync. The root store keeps a type alias
// (store.ScenePoint = scene.Point) and one-line delegate methods on *store.DB.
package scene

import (
	"database/sql"
	"fmt"

	"shingocore/domain"
)

// Point is one scene point: domain.ScenePoint under this package's name.
type Point = domain.ScenePoint

const selectCols = `id, area_name, instance_name, class_name, point_name, group_name, label, pos_x, pos_y, pos_z, dir, properties_json, synced_at`

func scanPoint(row interface{ Scan(...any) error }) (*Point, error) {
	var sp Point
	err := row.Scan(&sp.ID, &sp.AreaName, &sp.InstanceName, &sp.ClassName,
		&sp.PointName, &sp.GroupName, &sp.Label,
		&sp.PosX, &sp.PosY, &sp.PosZ, &sp.Dir,
		&sp.PropertiesJSON, &sp.SyncedAt)
	if err != nil {
		return nil, err
	}
	return &sp, nil
}

func scanPoints(rows *sql.Rows) ([]*Point, error) {
	var points []*Point
	for rows.Next() {
		sp, err := scanPoint(rows)
		if err != nil {
			return nil, err
		}
		points = append(points, sp)
	}
	return points, rows.Err()
}

// execer is whatever can run a statement: *sql.DB or *sql.Tx. The upserts take
// it so ReplaceArea runs the same statements inside a transaction; two copies
// of an upsert would drift, and a column added to one would stop being written
// by the other.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Upsert inserts or updates a scene point keyed by (area_name, instance_name).
func Upsert(db execer, sp *Point) error {
	_, err := db.Exec(`INSERT INTO scene_points (area_name, instance_name, class_name, point_name, group_name, label, pos_x, pos_y, pos_z, dir, properties_json, synced_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW())
		ON CONFLICT (area_name, instance_name) DO UPDATE SET
			class_name=EXCLUDED.class_name, point_name=EXCLUDED.point_name,
			group_name=EXCLUDED.group_name, label=EXCLUDED.label,
			pos_x=EXCLUDED.pos_x, pos_y=EXCLUDED.pos_y, pos_z=EXCLUDED.pos_z,
			dir=EXCLUDED.dir, properties_json=EXCLUDED.properties_json,
			synced_at=EXCLUDED.synced_at`,
		sp.AreaName, sp.InstanceName, sp.ClassName, sp.PointName, sp.GroupName, sp.Label,
		sp.PosX, sp.PosY, sp.PosZ, sp.Dir, sp.PropertiesJSON)
	return err
}

// List returns every scene point, ordered by area + class + instance.
func List(db *sql.DB) ([]*Point, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM scene_points ORDER BY area_name, class_name, instance_name`, selectCols))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPoints(rows)
}

// ListByClass returns all scene points of a given class.
func ListByClass(db *sql.DB, className string) ([]*Point, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM scene_points WHERE class_name=$1 ORDER BY area_name, instance_name`, selectCols), className)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPoints(rows)
}

// LocationsNamed returns the bin locations (GeneralLocation rows) with these
// instance names, one row per area that has the name: one statement. Dispatch
// reads it to learn which binTask keys a block's location lists.
func LocationsNamed(db *sql.DB, names []string) ([]*Point, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM scene_points
		WHERE class_name = 'GeneralLocation' AND instance_name = ANY($1::text[])
		ORDER BY area_name, instance_name`, selectCols), names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPoints(rows)
}

// ── The station alias: what a robot calls a place, and what Core calls it ──
//
// A robot reports the point it stands at (rbk_report.current_station), a map
// point such as AP102 or CP37, not a Core node name. A bin location carries the
// translation: a GeneralLocation row's instance_name is the station and its
// point_name the action point the robot reports. The queries below key on that
// row, not on an AP prefix: an ActionPoint may carry no station, and scene sync
// writes point_name for bin locations alone (scenesync, area.BinLocations).

// StationsForPointName returns the station names whose action point is this
// point, one per area. A slice, because point_name carries no unique
// constraint (the table's key is (area_name, instance_name)), so two mapped
// areas may each name an AP102; the caller should decline on more than one
// rather than pick.
func StationsForPointName(db *sql.DB, pointName string) ([]string, error) {
	rows, err := db.Query(`SELECT DISTINCT instance_name FROM scene_points
		WHERE class_name='GeneralLocation' AND point_name=$1 AND instance_name<>''
		ORDER BY instance_name`, pointName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// ClassOfPoint reports the class the scene holds for an instance name, so a
// refusal can say that CP37 is a charge point rather than that it is unknown.
// "" when no row names it.
//
// DISTINCT and LIMIT 1 for the same reason StationsForPointName returns a
// slice: instance names are unique per AREA, not globally. A point mapped in
// two areas is the same physical class in both, so one row answers the
// question this is asked for.
func ClassOfPoint(db *sql.DB, instanceName string) (string, error) {
	var class string
	err := db.QueryRow(`SELECT class_name FROM scene_points
		WHERE instance_name=$1 ORDER BY area_name LIMIT 1`, instanceName).Scan(&class)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return class, err
}

// CountStationPoints reports how many bin locations the scene holds at all. A
// refusal asks it to tell two situations apart: a point that is not a station
// on a map Core has synced (a fact about the floor), and a Core that has never
// synced a scene, where no point could resolve (a fact about Core).
func CountStationPoints(db *sql.DB) (int, error) {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM scene_points WHERE class_name='GeneralLocation'`).Scan(&n)
	return n, err
}

// ListByArea returns all scene points in a given area.
func ListByArea(db *sql.DB, areaName string) ([]*Point, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM scene_points WHERE area_name=$1 ORDER BY class_name, instance_name`, selectCols), areaName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPoints(rows)
}

// ── scene edges (drivable path segments, synced from advanced curves) ──

// Edge is one scene edge: domain.SceneEdge under this package's name.
type Edge = domain.SceneEdge

const edgeCols = `id, area_name, instance_name, class_name, from_name, to_name, from_x, from_y, to_x, to_y, ctrl1_x, ctrl1_y, ctrl2_x, ctrl2_y, synced_at`

func scanEdge(row interface{ Scan(...any) error }) (*Edge, error) {
	var se Edge
	err := row.Scan(&se.ID, &se.AreaName, &se.InstanceName, &se.ClassName,
		&se.FromName, &se.ToName,
		&se.FromX, &se.FromY, &se.ToX, &se.ToY,
		&se.Ctrl1X, &se.Ctrl1Y, &se.Ctrl2X, &se.Ctrl2Y,
		&se.SyncedAt)
	if err != nil {
		return nil, err
	}
	return &se, nil
}

// UpsertEdge inserts or updates a scene edge keyed by (area_name, instance_name).
// The control-handle columns are in the UPDATE clause as well as the INSERT: an
// edit that straightens a lane must NULL the handles already stored, or the map
// keeps drawing a bend the floor has lost. Inside ReplaceArea, which deletes
// the area first, the UPDATE branch runs for an instance named twice in one
// area.
// PIN: TestCoverage_SceneEdge_ControlHandlesRoundTrip
func UpsertEdge(db execer, se *Edge) error {
	_, err := db.Exec(`INSERT INTO scene_edges (area_name, instance_name, class_name, from_name, to_name, from_x, from_y, to_x, to_y, ctrl1_x, ctrl1_y, ctrl2_x, ctrl2_y, synced_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NOW())
		ON CONFLICT (area_name, instance_name) DO UPDATE SET
			class_name=EXCLUDED.class_name, from_name=EXCLUDED.from_name,
			to_name=EXCLUDED.to_name,
			from_x=EXCLUDED.from_x, from_y=EXCLUDED.from_y,
			to_x=EXCLUDED.to_x, to_y=EXCLUDED.to_y,
			ctrl1_x=EXCLUDED.ctrl1_x, ctrl1_y=EXCLUDED.ctrl1_y,
			ctrl2_x=EXCLUDED.ctrl2_x, ctrl2_y=EXCLUDED.ctrl2_y,
			synced_at=EXCLUDED.synced_at`,
		se.AreaName, se.InstanceName, se.ClassName, se.FromName, se.ToName,
		se.FromX, se.FromY, se.ToX, se.ToY,
		se.Ctrl1X, se.Ctrl1Y, se.Ctrl2X, se.Ctrl2Y)
	return err
}

// ListEdges returns every scene edge, ordered by area + instance.
func ListEdges(db *sql.DB) ([]*Edge, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM scene_edges ORDER BY area_name, instance_name`, edgeCols))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var edges []*Edge
	for rows.Next() {
		se, err := scanEdge(rows)
		if err != nil {
			return nil, err
		}
		edges = append(edges, se)
	}
	return edges, rows.Err()
}

// ReplaceArea swaps one area's points and edges in one transaction, so a
// reader sees the whole old set or the whole new set. As autocommit
// statements the delete would commit alone and leave the area with no edges
// for the length of the re-insert, and a confidence roll-up whose one read of
// scene_edges (robotconfidence.LoadSegments) landed there would snap none of
// the area's samples: they would count as orphans and the day would lose the
// area's lanes. That is a transaction boundary, which go test -race cannot
// see. Empty points and edges remove the area: the stale-area sweep's call.
// PIN: TestReplaceArea_FailureLeavesThePreviousSceneIntact
// PIN: TestReplaceArea_EmptyReplaceSweepsTheWholeArea
func ReplaceArea(db *sql.DB, areaName string, points []*Point, edges []*Edge) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("scene: begin replace of area %s: %w", areaName, err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	if _, err := tx.Exec(`DELETE FROM scene_points WHERE area_name=$1`, areaName); err != nil {
		return fmt.Errorf("scene: delete points for area %s: %w", areaName, err)
	}
	if _, err := tx.Exec(`DELETE FROM scene_edges WHERE area_name=$1`, areaName); err != nil {
		return fmt.Errorf("scene: delete edges for area %s: %w", areaName, err)
	}
	for _, sp := range points {
		if err := Upsert(tx, sp); err != nil {
			return fmt.Errorf("scene: upsert point %s in area %s: %w", sp.InstanceName, areaName, err)
		}
	}
	for _, se := range edges {
		if err := UpsertEdge(tx, se); err != nil {
			return fmt.Errorf("scene: upsert edge %s in area %s: %w", se.InstanceName, areaName, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("scene: commit replace of area %s: %w", areaName, err)
	}
	return nil
}

// ListAreas returns the distinct area names stored across scene points and
// edges. Scene sync reconciles this set against the fleet's current areas and
// sweeps a stored area the fleet no longer reports, so it leaves no ghost
// points on the map.
func ListAreas(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT area_name FROM scene_points
		UNION SELECT area_name FROM scene_edges ORDER BY area_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var areas []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		areas = append(areas, a)
	}
	return areas, rows.Err()
}
