// Package inventory holds Core's cross-aggregate inventory reads: the bin
// listing (bins, payloads, nodes and orders in one statement, one
// denormalized row per bin and manifest item), the lineside piles beside it,
// the payload guards' holders, the count cursors a fence reads, and the
// /inventory page's loop. The store package keeps one-line delegates on
// *store.DB; callers name inventory.Row directly.
package inventory

import (
	"database/sql"
	"fmt"
	"time"

	"shingo/protocol"
)

// Row is the denormalized inventory listing row.
type Row struct {
	GroupName string `json:"group_name"`
	LaneName  string `json:"lane_name"`
	NodeName  string `json:"node_name"`
	Zone      string `json:"zone"`

	BinID    int64  `json:"bin_id"`
	BinLabel string `json:"bin_label"`
	BinType  string `json:"bin_type"`
	Status   string `json:"status"`

	InTransit   bool   `json:"in_transit"`
	Destination string `json:"destination,omitempty"`

	PayloadCode string `json:"payload_code"`
	PartNumber  string `json:"part_number"`
	// Qty is derived at query time from UOPRemaining and the payload template's
	// line for this part (protocol.ManifestItem's count rule), not read off the
	// bin manifest. Zero when the template carries no line for the part.
	Qty          int64 `json:"qty"`
	UOPRemaining int   `json:"uop_remaining"`
	Confirmed    bool  `json:"confirmed"`
}

// inventorySQL is computed once at package init so the terminal-status
// list is injected from protocol.TerminalStatusSQLList() rather than
// being hand-rolled here.
var inventorySQL = fmt.Sprintf(`
WITH bin_items AS (
    -- Bins with manifest items
    -- qty is DERIVED from uop_remaining by protocol.ManifestItem's count rule:
    -- a template of one line (pl.lines = 1) lists the bin's count as it
    -- stands, and a kit's line is that count times its parts_per_cycle
    -- (protocol.LinePieces in SQL, pinned to it over the worked examples by
    -- TestListInventory_AgreesWithTheCountExamples). The
    -- manifest line carries no count of its own — it used to, and nothing
    -- rewrote that number as the bin was drawn down, so this column reported
    -- a stale count for every partially-consumed bin.
    -- The LEFT JOIN keeps a bin listed when its template has no line for
    -- the part; the count is then 0, which is the honest answer when the
    -- template cannot count it.
    -- EITHER KEY: the line is written as 'part_number' and every bin already on
    -- a plant floor carries 'catid'. Both spellings named the same thing, and a
    -- jsonb column is not rewritten under a running plant, so reads take the
    -- new key and fall back — matching domain.ManifestEntry.UnmarshalJSON.
    SELECT b.id AS bin_id, b.label AS bin_label, bt.code AS bin_type,
           b.node_id, b.status, b.payload_code, b.uop_remaining,
           b.manifest_confirmed AS confirmed, b.claimed_by,
           COALESCE(item->>'part_number', item->>'catid') AS part_number,
           COALESCE(b.uop_remaining * CASE WHEN pm.id IS NULL THEN NULL
                                           WHEN pl.lines = 1 THEN 1
                                           ELSE pm.parts_per_cycle END, 0)::bigint AS qty
    FROM bins b
    JOIN bin_types bt ON bt.id = b.bin_type_id
    LEFT JOIN payloads p ON p.code = b.payload_code
    LEFT JOIN (SELECT payload_id, count(*) AS lines
               FROM payload_manifest GROUP BY payload_id) pl ON pl.payload_id = p.id
    LEFT JOIN LATERAL jsonb_array_elements(
        CASE WHEN b.manifest IS NOT NULL AND b.manifest != 'null'
             AND jsonb_typeof(b.manifest->'items') = 'array'
             AND jsonb_array_length(b.manifest->'items') > 0
             THEN b.manifest->'items'
             ELSE NULL
        END
    ) AS item ON true
    LEFT JOIN payload_manifest pm
           ON pm.payload_id = p.id
          AND pm.part_number = COALESCE(item->>'part_number', item->>'catid')
    WHERE item IS NOT NULL

    UNION ALL

    -- Bins with no manifest items (empty or no manifest) - one row per bin
    SELECT b.id, b.label, bt.code,
           b.node_id, b.status, b.payload_code, b.uop_remaining,
           b.manifest_confirmed, b.claimed_by,
           '' AS part_number, 0 AS qty
    FROM bins b
    JOIN bin_types bt ON bt.id = b.bin_type_id
    WHERE b.manifest IS NULL
       OR b.manifest = 'null'
       OR jsonb_typeof(b.manifest->'items') != 'array'
       OR jsonb_array_length(b.manifest->'items') = 0
)
SELECT
    COALESCE(grp.name, '') AS group_name,
    CASE WHEN lane_type.code = 'LANE' THEN COALESCE(lane.name, '') ELSE '' END AS lane_name,
    COALESCE(n.name, '') AS node_name,
    COALESCE(n.zone, '') AS zone,
    bi.bin_id, bi.bin_label, bi.bin_type, bi.status,
    (bi.claimed_by IS NOT NULL AND o.id IS NOT NULL) AS in_transit,
    COALESCE(o.delivery_node, '') AS destination,
    COALESCE(bi.payload_code, '') AS payload_code,
    COALESCE(bi.part_number, '') AS part_number,
    COALESCE(bi.qty, 0) AS qty,
    bi.uop_remaining,
    bi.confirmed
FROM bin_items bi
LEFT JOIN nodes n ON n.id = bi.node_id
LEFT JOIN nodes lane ON lane.id = n.parent_id
LEFT JOIN node_types lane_type ON lane_type.id = lane.node_type_id
LEFT JOIN nodes grp ON grp.id = COALESCE(
    CASE WHEN lane_type.code = 'LANE' THEN lane.parent_id ELSE lane.id END,
    n.parent_id
)
LEFT JOIN node_types grp_type ON grp_type.id = grp.node_type_id AND grp_type.code = 'NGRP'
LEFT JOIN orders o ON o.id = bi.claimed_by
    AND o.status NOT IN (%s)
ORDER BY group_name, lane_name, COALESCE(n.depth, 0), node_name, bi.bin_label, bi.part_number
`, protocol.TerminalStatusSQLList())

// List returns one denormalized inventory row per (bin, manifest item).
func List(db *sql.DB) ([]Row, error) {
	rows, err := db.Query(inventorySQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []Row
	for rows.Next() {
		var r Row
		if err := rows.Scan(
			&r.GroupName, &r.LaneName, &r.NodeName, &r.Zone,
			&r.BinID, &r.BinLabel, &r.BinType, &r.Status,
			&r.InTransit, &r.Destination,
			&r.PayloadCode, &r.PartNumber, &r.Qty, &r.UOPRemaining, &r.Confirmed,
		); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

// BucketRow is the denormalized lineside_buckets listing row behind the Bins
// page's lineside section (bins-lineside.js) and the export's second sheet. It
// mirrors Row's naming, so the renderer reuses the cell/lane/node columns
// beside the bucket's own fields. State is the pile's stored state, the one
// the Edge's level carries: "active" (on hand, counted) or "stranded" (what
// was left at the node's cutover, a count anomaly that never counts).
type BucketRow struct {
	ID        int64  `json:"id"`
	GroupName string `json:"group_name"`
	LaneName  string `json:"lane_name"`
	NodeName  string `json:"node_name"`
	Zone      string `json:"zone"`

	// StationUID is the station that last sent this row's level; attribute data,
	// not identity.
	StationUID  string `json:"station"`
	PayloadCode string `json:"payload_code"`
	Qty         int    `json:"qty"`
	State       string `json:"state"`
	// UpdatedAt is the last time this row's level changed. Surfaced so the
	// Bins page can colour stale active rows (amber >7d, coral >30d).
	UpdatedAt time.Time `json:"updated_at"`
}

// linesideBucketsSQL mirrors the bin listing's join (cell → lane → node), so
// both group alike; a node with no lane or group parent shows empty
// group_name and lane_name. It joins on core_node_name = nodes.name, the name
// both sides share (an Edge's node ids are its own, and a join on one rendered
// piles under the wrong node). COALESCE(n.name, b.core_node_name) keeps the
// name the Edge sent when Core has no such node (a rename in progress).
const linesideBucketsSQL = `
SELECT
    b.id,
    COALESCE(grp.name, '') AS group_name,
    CASE WHEN lane_type.code = 'LANE' THEN COALESCE(lane.name, '') ELSE '' END AS lane_name,
    COALESCE(n.name, b.core_node_name) AS node_name,
    COALESCE(n.zone, '') AS zone,
    b.station_uid, b.payload_code, b.state,
    b.qty, b.updated_at
FROM lineside_buckets b
LEFT JOIN nodes n ON n.name = b.core_node_name
LEFT JOIN nodes lane ON lane.id = n.parent_id
LEFT JOIN node_types lane_type ON lane_type.id = lane.node_type_id
LEFT JOIN nodes grp ON grp.id = COALESCE(
    CASE WHEN lane_type.code = 'LANE' THEN lane.parent_id ELSE lane.id END,
    n.parent_id
)
LEFT JOIN node_types grp_type ON grp_type.id = grp.node_type_id AND grp_type.code = 'NGRP'
ORDER BY group_name, b.station_uid, COALESCE(n.depth, 0), node_name, b.payload_code, b.state
`

// ListLinesideBuckets returns every lineside_buckets row joined to the node
// hierarchy, ordered by cell, station, node, part and state for stable
// grouping on screen. An empty table returns nil.
func ListLinesideBuckets(db *sql.DB) ([]BucketRow, error) {
	rows, err := db.Query(linesideBucketsSQL)
	if err != nil {
		return nil, fmt.Errorf("query lineside_buckets: %w", err)
	}
	defer rows.Close()

	var out []BucketRow
	for rows.Next() {
		var r BucketRow
		if err := rows.Scan(
			&r.ID,
			&r.GroupName, &r.LaneName, &r.NodeName, &r.Zone,
			&r.StationUID, &r.PayloadCode, &r.State, &r.Qty, &r.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan lineside_buckets row: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
