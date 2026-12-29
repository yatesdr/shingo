package store

import (
	"database/sql"
	"fmt"
	"strings"

	"shingocore/store/schema"
)

// v215 adds two rules for a node's depth, on the rows v214 left:
//
//   - nodes_parented_has_depth: a physical node with a parent has a depth. A
//     CHECK, so a write that gives a node a parent gives it its depth in the
//     same statement (nodes.placedDepth).
//   - nodes_lane_depth_unique: no two children of one LANE share a depth. A
//     constraint trigger deferred to commit, so a reorder may write its depths
//     in any order in one transaction. It reads each row as it stands when it
//     runs, holds the lane's two-key advisory lock (key 215, apart from the
//     lane gate's one-key lock), and raises unique_violation naming the slots.
//
// Up refuses a database where either does not hold, naming the nodes; it
// moves nothing of its own choosing. Down drops both.
// PIN: TestV215_TheDepthRulesHoldAndDownDropsThem
const (
	v215Check   = "nodes_parented_has_depth"
	v215Trigger = "nodes_lane_depth_unique"
)

// v215Function is the trigger's function. It checks the lane the row stands
// in, and, for a row that is a LANE, the lane it is.
const v215Function = `CREATE OR REPLACE FUNCTION nodes_lane_depth_unique() RETURNS trigger
	LANGUAGE plpgsql AS $fn$
DECLARE
  lane_type bigint := (SELECT id FROM node_types WHERE code = 'LANE');
  row_parent bigint;
  row_type bigint;
  lane bigint;
  taken text;
BEGIN
  -- The row as it stands now, not as the statement that fired left it: a
  -- reorder writes a slot more than once before commit.
  SELECT parent_id, node_type_id INTO row_parent, row_type FROM nodes WHERE id = NEW.id;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;
  FOREACH lane IN ARRAY ARRAY[row_parent, CASE WHEN row_type = lane_type THEN NEW.id END] LOOP
    CONTINUE WHEN lane IS NULL;
    CONTINUE WHEN NOT EXISTS (SELECT 1 FROM nodes l WHERE l.id = lane AND l.node_type_id = lane_type);
    PERFORM pg_advisory_xact_lock(215, (lane % 2147483647)::int);
    SELECT string_agg(format('%s and %s at depth %s', a.name, b.name, a.depth), '; ' ORDER BY a.depth)
      INTO taken
      FROM nodes a JOIN nodes b ON b.parent_id = a.parent_id AND b.depth = a.depth AND b.id > a.id
     WHERE a.parent_id = lane;
    IF taken IS NOT NULL THEN
      RAISE EXCEPTION 'lane %: two slots at one depth (%)', (SELECT name FROM nodes WHERE id = lane), taken
        USING ERRCODE = 'unique_violation', CONSTRAINT = 'nodes_lane_depth_unique';
    END IF;
  END LOOP;
  RETURN NULL;
END
$fn$`

// v215Violations names the rows that break either rule, or none.
const v215Violations = `
	SELECT 'no depth: ' || c.name || ' (in ' || p.name || ')'
	  FROM nodes c JOIN nodes p ON p.id = c.parent_id
	 WHERE NOT c.is_synthetic AND c.depth IS NULL
	UNION ALL
	SELECT 'one depth: ' || a.name || ' and ' || b.name || ' at ' || a.depth || ' (in ' || l.name || ')'
	  FROM nodes a JOIN nodes b ON b.parent_id = a.parent_id AND b.depth = a.depth AND b.id > a.id
	  JOIN nodes l ON l.id = a.parent_id
	 WHERE l.node_type_id = (SELECT id FROM node_types WHERE code = 'LANE')
	ORDER BY 1`

func v215Up(tx *sql.Tx) error {
	if err := migrationExec(tx, "v215 lock", `LOCK TABLE nodes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	rows, err := tx.Query(v215Violations)
	if err != nil {
		return fmt.Errorf("v215 read the rows that break the depth rules: %w", err)
	}
	var bad []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return fmt.Errorf("v215 read the rows that break the depth rules: %w", err)
		}
		bad = append(bad, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("v215 read the rows that break the depth rules: %w", err)
	}
	if len(bad) > 0 {
		return fmt.Errorf("v215: %d node(s) break the depth rules; give each a depth of its own (the node's Depth) and install again: %s",
			len(bad), strings.Join(bad, "; "))
	}
	for _, s := range []struct{ step, q string }{
		{"v215 check", `ALTER TABLE nodes DROP CONSTRAINT IF EXISTS ` + v215Check + `,
			ADD CONSTRAINT ` + v215Check + ` CHECK (is_synthetic OR parent_id IS NULL OR depth IS NOT NULL)`},
		{"v215 function", v215Function},
		{"v215 trigger", `DROP TRIGGER IF EXISTS ` + v215Trigger + ` ON nodes`},
		{"v215 trigger", `CREATE CONSTRAINT TRIGGER ` + v215Trigger + `
			AFTER INSERT OR UPDATE OF parent_id, depth, node_type_id ON nodes
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION nodes_lane_depth_unique()`},
	} {
		if err := migrationExec(tx, s.step, s.q); err != nil {
			return err
		}
	}
	return nil
}

func v215Verify(q schema.Querier) bool {
	var trigger bool
	if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = $1
		AND tgrelid = 'nodes'::regclass)`, v215Trigger).Scan(&trigger); err != nil {
		return false
	}
	return trigger && schema.ConstraintExists(q, "nodes", v215Check)
}

func v215Down(tx *sql.Tx) error {
	for _, s := range []struct{ step, q string }{
		{"v215 down trigger", `DROP TRIGGER IF EXISTS ` + v215Trigger + ` ON nodes`},
		{"v215 down function", `DROP FUNCTION IF EXISTS nodes_lane_depth_unique()`},
		{"v215 down check", `ALTER TABLE nodes DROP CONSTRAINT IF EXISTS ` + v215Check},
	} {
		if err := migrationExec(tx, s.step, s.q); err != nil {
			return err
		}
	}
	return nil
}
