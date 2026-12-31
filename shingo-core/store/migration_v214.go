package store

import "strings"

import "database/sql"

// v214 makes a group's rows what the group pop-up keeps, in five data steps:
//
//   - a group with asrs_enabled 'off' loses its retrieve_algorithm and
//     store_algorithm rows, then every asrs_enabled row goes: the resolver read
//     the defaults for an 'off' group, and with the keys gone it still does;
//   - a physical node directly under a group (NGRP) takes depth 1, from none or
//     any other: a group's direct children are flat positions;
//   - a LANE node's own depth goes: it ranks nothing;
//   - the rows of keys no code reads go: maintenance_station and
//     strict_sourcing (kanbans columns now), role and lane_gate_point.
//
// Each row changed is first recorded in audit_log (actor 'migration v214';
// action 'property:<key>' with its value, or 'depth' with the old depth, ''
// for none); down puts back what was recorded and deletes the records. No
// verify: re-applied, it could delete keys set since, so its row is trusted.
// PIN: TestV214_TheGroupRowsAndDownPutsThemBack

const v214Actor = "migration v214"

// v214DeadKeys are the keys no code reads.
var v214DeadKeys = []string{"maintenance_station", "strict_sourcing", "role", "lane_gate_point"}

// v214FlatChild is a physical direct child of a group at a depth other than 1.
const v214FlatChild = `c.is_synthetic = false AND c.depth IS DISTINCT FROM 1
	AND EXISTS (SELECT 1 FROM nodes p JOIN node_types pt ON pt.id = p.node_type_id
	             WHERE p.id = c.parent_id AND pt.code = 'NGRP')`

// v214LaneNode is a LANE node with a depth of its own.
const v214LaneNode = `c.depth IS NOT NULL
	AND c.node_type_id = (SELECT id FROM node_types WHERE code = 'LANE')`

func v214Up(tx *sql.Tx) error {
	if err := migrationExec(tx, "v214 lock", `LOCK TABLE nodes, node_properties IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	steps := []struct{ step, q string }{
		// The off groups' algorithm keys, then the switch.
		{"v214 record the off groups' algorithms", `INSERT INTO audit_log (entity_type, entity_id, action, old_value, new_value, actor)
			SELECT 'node', p.node_id, 'property:' || p.key, p.value, '', '` + v214Actor + `'
			FROM node_properties p ` + v214OffGroupKeys},
		{"v214 delete the off groups' algorithms", `DELETE FROM node_properties p ` + v214OffGroupKeys},
		{"v214 record asrs_enabled", v214RecordKeys(`'asrs_enabled'`)},
		{"v214 delete asrs_enabled", `DELETE FROM node_properties WHERE key = 'asrs_enabled'`},
		// A group's physical children at 1.
		{"v214 record flat depths", v214RecordDepths(v214FlatChild, `'1'`)},
		{"v214 flat depths to 1", `UPDATE nodes c SET depth = 1, updated_at = NOW() WHERE ` + v214FlatChild},
		// A LANE's own depth.
		{"v214 record lane depths", v214RecordDepths(v214LaneNode, `''`)},
		{"v214 lane depths to none", `UPDATE nodes c SET depth = NULL, updated_at = NOW() WHERE ` + v214LaneNode},
		// The dead keys.
		{"v214 record dead keys", v214RecordKeys(v214DeadKeyList())},
		{"v214 delete dead keys", `DELETE FROM node_properties WHERE key IN (` + v214DeadKeyList() + `)`},
	}
	for _, s := range steps {
		if err := migrationExec(tx, s.step, s.q); err != nil {
			return err
		}
	}
	return nil
}

// v214OffGroupKeys is the WHERE of a group's algorithm-key rows where the
// group has asrs_enabled = 'off'.
const v214OffGroupKeys = `WHERE p.key IN ('retrieve_algorithm', 'store_algorithm')
	AND EXISTS (SELECT 1 FROM node_properties a WHERE a.node_id = p.node_id
	             AND a.key = 'asrs_enabled' AND a.value = 'off')
	AND EXISTS (SELECT 1 FROM nodes g JOIN node_types gt ON gt.id = g.node_type_id
	             WHERE g.id = p.node_id AND gt.code = 'NGRP')`

func v214DeadKeyList() string {
	var list strings.Builder
	for i, k := range v214DeadKeys {
		if i > 0 {
			list.WriteString(", ")
		}
		list.WriteString("'" + k + "'")
	}
	return list.String()
}

// v214RecordKeys records the property rows with the keys in list.
func v214RecordKeys(list string) string {
	return `INSERT INTO audit_log (entity_type, entity_id, action, old_value, new_value, actor)
		SELECT 'node', node_id, 'property:' || key, value, '', '` + v214Actor + `'
		FROM node_properties WHERE key IN (` + list + `)`
}

// v214RecordDepths records the depth of each node c where cond holds.
func v214RecordDepths(cond, newValue string) string {
	return `INSERT INTO audit_log (entity_type, entity_id, action, old_value, new_value, actor)
		SELECT 'node', c.id, 'depth', COALESCE(c.depth::text, ''), ` + newValue + `, '` + v214Actor + `'
		FROM nodes c WHERE ` + cond
}

// v214Down puts back what up recorded: each property row whose node is still
// there and holds no row of that key, and each node's depth, none
// included.
func v214Down(tx *sql.Tx) error {
	if err := migrationExec(tx, "v214 down lock", `LOCK TABLE nodes, node_properties IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	for _, s := range []struct{ step, q string }{
		{"v214 down properties", `INSERT INTO node_properties (node_id, key, value)
			SELECT a.entity_id, substr(a.action, length('property:') + 1), a.old_value
			FROM audit_log a JOIN nodes n ON n.id = a.entity_id
			WHERE a.actor = '` + v214Actor + `' AND a.action LIKE 'property:%'
			ON CONFLICT (node_id, key) DO NOTHING`},
		{"v214 down depths", `UPDATE nodes n SET depth = NULLIF(a.old_value, '')::int, updated_at = NOW()
			FROM audit_log a
			WHERE a.actor = '` + v214Actor + `' AND a.action = 'depth' AND a.entity_id = n.id`},
		{"v214 down records", `DELETE FROM audit_log WHERE actor = '` + v214Actor + `'`},
	} {
		if err := migrationExec(tx, s.step, s.q); err != nil {
			return err
		}
	}
	return nil
}
