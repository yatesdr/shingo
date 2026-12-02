package sceneversion

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"shingocore/scenemap"
)

// The .smap archive and the area and reflector version streams. These come on
// the robot's transport, gated by current_map_md5, on their own timeline from
// the lane versions (RDS's /scene, gated by scene_md5); the diff row is what
// relates an edit seen on one to an edit seen on the other.

// MapSnapshot is one observed .smap.
type MapSnapshot struct {
	MapName     string
	MapMD5      string
	SourceRobot string
	// Raw is the bytes the robot sent, unaltered.
	Raw        []byte
	Parsed     *scenemap.Map
	ObservedAt time.Time
}

// MapSyncResult reports what one map observation did.
type MapSyncResult struct {
	DiffResult
	MapVersionID int64
	// Unchanged is true when the content hash matched the current version:
	// nothing was archived, and the version was stamped confirmed.
	Unchanged bool
	// Reopened is true when the content hash matched an OLDER version — the
	// map was edited back — and that version became current again.
	Reopened bool
	// StoredBytes and CloudBytes are what the archive actually cost, after
	// compression and after the scan cloud was split out.
	StoredBytes int
	CloudBytes  int
	// EmptyReflectorAreas counts, on every sync, declared reflector zones
	// holding no reflectors.
	EmptyReflectorAreas int
}

func (r MapSyncResult) String() string {
	if r.Unchanged {
		return "map unchanged"
	}
	if r.Reopened {
		return fmt.Sprintf("map_version=%d reopened (edited back) %s empty_reflector_areas=%d",
			r.MapVersionID, r.DiffResult.String(), r.EmptyReflectorAreas)
	}
	return fmt.Sprintf("map_version=%d %s body=%dB cloud=%dB empty_reflector_areas=%d",
		r.MapVersionID, r.DiffResult.String(), r.StoredBytes, r.CloudBytes,
		r.EmptyReflectorAreas)
}

// ApplyMapSnapshot archives a .smap and versions its areas and reflectors.
// Idempotent on content, not time: the same map observed again writes no row
// and no diff and stamps confirmed_at, which the map sync's daily floor reads.
// The hash is over the raw bytes the robot sent, since a re-encoding would
// change with Go's map order. Content matching an older, superseded row (A, B,
// then A) is an edit: it opens a diff and makes that row current again, with
// its areas and reflectors re-versioned, and no new row, as (map_name,
// content_sha) is unique.
// PIN: TestMapSync_EditedBackMapIsFetchedOnce
// PIN: TestMapScan_EditedBackVersionGetsItsScanBack
func ApplyMapSnapshot(db *sql.DB, snap MapSnapshot, previousSync *time.Time) (MapSyncResult, error) {
	var res MapSyncResult
	if snap.Parsed == nil {
		return res, fmt.Errorf("sceneversion: map snapshot has no parsed content")
	}
	sum := sha256.Sum256(snap.Raw)
	contentSHA := hex.EncodeToString(sum[:])

	// Already have this exact map?
	var existingID int64
	var current bool
	err := db.QueryRow(
		`SELECT id, superseded_at IS NULL FROM scene_map_versions WHERE map_name=$1 AND content_sha=$2`,
		snap.MapName, contentSHA).Scan(&existingID, &current)
	if err == nil && current {
		if _, err := db.Exec(`UPDATE scene_map_versions SET confirmed_at=$1
			WHERE id=$2 AND (confirmed_at IS NULL OR confirmed_at < $1)`, snap.ObservedAt, existingID); err != nil {
			return res, fmt.Errorf("sceneversion: confirm map version: %w", err)
		}
		res.Unchanged = true
		res.MapVersionID = existingID
		return res, nil
	}
	reopen := err == nil
	if err != nil && err != sql.ErrNoRows {
		return res, fmt.Errorf("sceneversion: look up map version: %w", err)
	}

	// Split even on a re-open: the version becoming current gets back the scan
	// it lost when it was superseded.
	body, cloud, err := splitAndCompress(snap.Raw)
	if err != nil {
		return res, err
	}
	if !reopen {
		res.StoredBytes = len(body)
	}
	res.CloudBytes = len(cloud)

	tx, err := db.Begin()
	if err != nil {
		return res, fmt.Errorf("sceneversion: begin: %w", err)
	}
	defer tx.Rollback()

	if err := tx.QueryRow(
		`INSERT INTO scene_diffs (source, gate_hash, observed_at, previous_sync)
		 VALUES ($1,$2,$3,$4) RETURNING id`,
		SourceRobotSmap, snap.MapMD5, snap.ObservedAt, previousSync).Scan(&res.DiffID); err != nil {
		return res, fmt.Errorf("sceneversion: open map diff: %w", err)
	}

	// Close the previous version, not delete it: the history is the record. It
	// keeps its row, body_gz, diff and links and loses scan_cloud_gz, which
	// nothing reads and is most of the table's bytes; the rule is the version's
	// state, not its age.
	// PIN: TestMapScan_SupersededVersionLosesOnlyItsScan
	if _, err := tx.Exec(
		`UPDATE scene_map_versions SET superseded_at=$1, scan_cloud_gz=NULL
		  WHERE map_name=$2 AND superseded_at IS NULL`,
		snap.ObservedAt, snap.MapName); err != nil {
		return res, fmt.Errorf("sceneversion: supersede map version: %w", err)
	}

	if reopen {
		if _, err := tx.Exec(
			`UPDATE scene_map_versions SET superseded_at=NULL, confirmed_at=$1,
			        scan_cloud_gz=COALESCE(scan_cloud_gz, $3) WHERE id=$2`,
			snap.ObservedAt, existingID, cloud); err != nil {
			return res, fmt.Errorf("sceneversion: reopen map version: %w", err)
		}
		res.MapVersionID, res.Reopened = existingID, true
	} else if err := tx.QueryRow(
		`INSERT INTO scene_map_versions
		   (map_name, content_sha, map_md5, source_robot, body_gz, scan_cloud_gz,
		    raw_bytes, synced_at, diff_id)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`,
		snap.MapName, contentSHA, snap.MapMD5, snap.SourceRobot,
		body, cloud, len(snap.Raw), snap.ObservedAt, res.DiffID).Scan(&res.MapVersionID); err != nil {
		return res, fmt.Errorf("sceneversion: insert map version: %w", err)
	}

	added, changed, removed, deltas, empty, err := applyAreas(tx, snap, res.DiffID, res.MapVersionID)
	if err != nil {
		return res, err
	}
	res.Added, res.Changed, res.Removed = added, changed, removed
	res.EmptyReflectorAreas = empty

	ra, rc, rr, err := applyReflectors(tx, snap, res.DiffID, res.MapVersionID)
	if err != nil {
		return res, err
	}
	res.Added += ra
	res.Changed += rc
	res.Removed += rr

	res.MedianDelta, res.MaxDelta = medianAndMax(deltas)
	if _, err := tx.Exec(
		`UPDATE scene_diffs
		    SET objects_added=$1, objects_changed=$2, objects_removed=$3,
		        median_delta_m=$4, max_delta_m=$5
		  WHERE id=$6`,
		res.Added, res.Changed, res.Removed,
		nullable(res.MedianDelta, len(deltas)), nullable(res.MaxDelta, len(deltas)),
		res.DiffID); err != nil {
		return res, fmt.Errorf("sceneversion: complete map diff: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("sceneversion: commit: %w", err)
	}
	return res, nil
}

// applyAreas versions the declared areas.
func applyAreas(tx *sql.Tx, snap MapSnapshot, diffID, mapVersionID int64) (
	added, changed, removed int, deltas []float64, emptyReflectorAreas int, err error) {

	type openArea struct {
		id      int64
		defHash string
		polygon []scenemap.Point
	}
	open := map[string]openArea{}
	rows, err := tx.Query(
		`SELECT id, area_name, def_hash, polygon FROM scene_areas WHERE valid_to IS NULL`)
	if err != nil {
		return 0, 0, 0, nil, 0, fmt.Errorf("sceneversion: load open areas: %w", err)
	}
	for rows.Next() {
		var a openArea
		var name string
		var poly []byte
		if err := rows.Scan(&a.id, &name, &a.defHash, &poly); err != nil {
			rows.Close()
			return 0, 0, 0, nil, 0, err
		}
		if err := json.Unmarshal(poly, &a.polygon); err != nil {
			rows.Close()
			return 0, 0, 0, nil, 0, fmt.Errorf("sceneversion: decode polygon %s: %w", name, err)
		}
		open[name] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, 0, nil, 0, err
	}

	seen := map[string]bool{}
	for _, a := range snap.Parsed.Areas {
		seen[a.Name] = true
		fp := scenemap.AreaFingerprint(a)
		reflectors := snap.Parsed.ReflectorsInside(a)
		if a.Class == scenemap.ClassReflectorArea && reflectors == 0 {
			emptyReflectorAreas++
		}
		prev, exists := open[a.Name]
		if exists && prev.defHash == fp.DefHash {
			continue
		}
		var supersedes *int64
		var delta *float64
		if exists {
			supersedes = &prev.id
			if d := scenemap.MaxVertexDelta(prev.polygon, a.Polygon); !isInf(d) {
				delta = &d
				deltas = append(deltas, d)
			}
			if _, err := tx.Exec(`UPDATE scene_areas SET valid_to=$1 WHERE id=$2`,
				snap.ObservedAt, prev.id); err != nil {
				return 0, 0, 0, nil, 0, fmt.Errorf("sceneversion: close area %s: %w", a.Name, err)
			}
			changed++
		} else {
			added++
		}
		polyJSON, _ := json.Marshal(a.Polygon)
		propsJSON, _ := json.Marshal(a.Properties)
		if _, err := tx.Exec(
			`INSERT INTO scene_areas
			   (area_name, class_name, polygon, reflector_count, color_pen, color_brush,
			    properties, shape_hash, def_hash, max_vertex_delta_m, supersedes_id,
			    diff_id, map_version_id, valid_from)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
			a.Name, a.Class, polyJSON, reflectors, a.ColorPen, a.ColorBrush,
			propsJSON, fp.ShapeHash, fp.DefHash, delta, supersedes,
			diffID, mapVersionID, snap.ObservedAt); err != nil {
			return 0, 0, 0, nil, 0, fmt.Errorf("sceneversion: insert area %s: %w", a.Name, err)
		}
	}
	for name, prev := range open {
		if seen[name] {
			continue
		}
		if _, err := tx.Exec(`UPDATE scene_areas SET valid_to=$1 WHERE id=$2`,
			snap.ObservedAt, prev.id); err != nil {
			return 0, 0, 0, nil, 0, fmt.Errorf("sceneversion: close removed area %s: %w", name, err)
		}
		removed++
	}
	return added, changed, removed, deltas, emptyReflectorAreas, nil
}

// applyReflectors versions the reflector positions. Identity is the position:
// the vendor gives a reflector no id and its index is not stable across edits,
// so a reflector that moves is one removed and one added, since nothing links
// the two.
func applyReflectors(tx *sql.Tx, snap MapSnapshot, diffID, mapVersionID int64) (
	added, changed, removed int, err error) {

	open := map[string]int64{} // shape hash -> row id
	rows, err := tx.Query(
		`SELECT id, shape_hash FROM scene_reflectors WHERE valid_to IS NULL`)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("sceneversion: load open reflectors: %w", err)
	}
	for rows.Next() {
		var id int64
		var h string
		if err := rows.Scan(&id, &h); err != nil {
			rows.Close()
			return 0, 0, 0, err
		}
		open[h] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, 0, err
	}

	seen := map[string]bool{}
	for _, r := range snap.Parsed.Reflectors {
		fp := scenemap.ReflectorFingerprint(r)
		seen[fp.ShapeHash] = true
		if _, exists := open[fp.ShapeHash]; exists {
			continue
		}
		if _, err := tx.Exec(
			`INSERT INTO scene_reflectors
			   (kind, x, y, width, shape_hash, diff_id, map_version_id, valid_from)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			r.Kind, r.X, r.Y, r.Width, fp.ShapeHash, diffID, mapVersionID,
			snap.ObservedAt); err != nil {
			return 0, 0, 0, fmt.Errorf("sceneversion: insert reflector: %w", err)
		}
		added++
	}
	for h, id := range open {
		if seen[h] {
			continue
		}
		if _, err := tx.Exec(`UPDATE scene_reflectors SET valid_to=$1 WHERE id=$2`,
			snap.ObservedAt, id); err != nil {
			return 0, 0, 0, fmt.Errorf("sceneversion: close removed reflector: %w", err)
		}
		removed++
	}
	return added, changed, removed, nil
}

// splitAndCompress separates the laser scan cloud (normalPosList) from
// everything else and gzips both. The cloud is most of a map's bytes and the
// least likely thing anyone asks for; the rest (areas, reflectors, points,
// curves, annotation lines) is about 1 MB gzipped, so splitting lets a
// superseded version drop its cloud and keep its record. BYTEA of gzipped bytes
// rather than JSONB: nothing queries into it (the parsed tables are read), and
// JSONB would store the scan's per-point keys undeduplicated and parse on
// every insert.
func splitAndCompress(raw []byte) (body, cloud []byte, err error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		// Unparseable: archive it whole rather than lose it, since it is the
		// one artifact that could explain why.
		gz, gerr := gzipBytes(raw)
		return gz, nil, gerr
	}
	cloudDoc := map[string]json.RawMessage{}
	for _, k := range []string{"normalPosList", "rssiPosList"} {
		if v, ok := doc[k]; ok {
			cloudDoc[k] = v
			delete(doc, k)
		}
	}
	bodyJSON, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, fmt.Errorf("sceneversion: re-encode map body: %w", err)
	}
	if body, err = gzipBytes(bodyJSON); err != nil {
		return nil, nil, err
	}
	if len(cloudDoc) == 0 {
		return body, nil, nil
	}
	cloudJSON, err := json.Marshal(cloudDoc)
	if err != nil {
		return nil, nil, fmt.Errorf("sceneversion: re-encode scan cloud: %w", err)
	}
	cloud, err = gzipBytes(cloudJSON)
	return body, cloud, err
}

func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, fmt.Errorf("sceneversion: gzip: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("sceneversion: gzip close: %w", err)
	}
	return buf.Bytes(), nil
}
