package store

import (
	"database/sql"
	"fmt"
	"strings"

	"shingocore/store/schema"
)

// v192 — bin_loader_home_bin_types dropped: a loader window's own carrier
// list, the second store beside its node's Allowed Bin Types (owner, sixth
// answers item 5, 2026-11-28: "yeah id prefer one list"; this migration is the
// one the owner approved, with its down). The loader page reads and writes the
// node's Allowed Bin Types, and every reader asks binresolver.CarrierAllowedAt.
//
// THE UP LOSES NO LIST. A window's two lists are the loader page's (its rows
// here) and the Allowed Bin Types its node has: its own, or with none of its
// own the one it inherits from the nearest group above it that has one. For
// each window with rows here:
//   - its node has no Allowed Bin Types, own or inherited: the rows are carried
//     into node_bin_types, and the node takes bin_type_mode 'specific', so the
//     list the node holds is the list the window had;
//   - its node has its own list, the same types: nothing to carry, and the node
//     takes 'specific' (the list it holds is the one that applies);
//   - its node inherits a list, the same types: nothing changes, and it goes on
//     inheriting, so it follows its group's list as before;
//   - its node's list, own or inherited, and the window's differ: v192
//     REFUSES, naming every such window with both lists, and changes nothing
//     (its transaction rolls back, Core does not start, the database stays at
//     v191). The person installing makes the two lists one on the release
//     before (the loader page's list or the nodes page's) and installs again.
//     The release before read the two lists together for its pulls (a cart
//     both admitted) and the window's alone for its clear and its mix, so where
//     they differ no one list keeps every reader as it was. Pinned by
//     TestV192_TwoListsThatDisagreeRefuseTheUpgrade.
//
// Neither plant has a row here (HOP and SPR, read 2026-11-28), so at both the
// up carries nothing and drops an empty table. It used to carry an inherited
// window's rows into its node as its own list, which stopped it inheriting and,
// where the window's list held types outside its group's, widened its pulls
// (seen by lane m-carrier, sixth answers item 5; never run: both plants are at
// v190).
//
// DOWN PUTS BACK WHAT THE RELEASE BEFORE READS. It makes the table again as the
// baseline declared it and fills it, for every loader window whose node's
// Allowed Bin Types are not empty (as GetEffectiveBinTypes reads them: 'all'
// none, 'specific' its own, else the nearest node up its groups that has any),
// with that list. The release before reads the window's list where this build
// reads the node's (its clear, its cancelled return, its carrier mix) and both
// where this build reads the node's (its pulls), so with the two equal it picks
// and pulls as this build did. The node lists stay as they are. Pinned by
// TestV192_DownTakesTheOldReadsAndTheyAnswerAsThisBuild.
//
// One transaction (the runner's). Idempotent (a re-run finds no table).

// v192Disagreements is every window whose list (bin_loader_home_bin_types) is
// not the same set as the Allowed Bin Types its node has, its own (own) or,
// with none of its own, the one it inherits (inherited: v192EffectiveLists),
// each as a person finds it: the node's name and both lists by code. A window
// whose node has neither is not one: its list is carried.
const v192Disagreements = `
	WITH win AS (
	  SELECT t.position_node_id AS id, string_agg(bt.code, ', ' ORDER BY bt.code) AS codes,
	         array_agg(t.bin_type_id ORDER BY t.bin_type_id) AS ids
	    FROM bin_loader_home_bin_types t JOIN bin_types bt ON bt.id = t.bin_type_id
	   GROUP BY t.position_node_id),
	own AS (
	  SELECT x.node_id AS id, string_agg(bt.code, ', ' ORDER BY bt.code) AS codes,
	         array_agg(x.bin_type_id ORDER BY x.bin_type_id) AS ids
	    FROM node_bin_types x JOIN bin_types bt ON bt.id = x.bin_type_id
	   GROUP BY x.node_id),
	inherited AS (
	  SELECT e.win AS id, string_agg(bt.code, ', ' ORDER BY bt.code) AS codes,
	         array_agg(e.bin_type_id ORDER BY e.bin_type_id) AS ids
	    FROM (` + v192EffectiveLists + `) e JOIN bin_types bt ON bt.id = e.bin_type_id
	   GROUP BY e.win)
	SELECT n.name || ': the loader page lists ' || win.codes || '; its Allowed Bin Types' ||
	       CASE WHEN own.id IS NULL THEN ', from its group, are ' || inherited.codes
	            ELSE ' are ' || own.codes END
	  FROM win JOIN nodes n ON n.id = win.id
	  LEFT JOIN own ON own.id = win.id
	  LEFT JOIN inherited ON inherited.id = win.id
	 WHERE (own.id IS NOT NULL AND win.ids <> own.ids)
	    OR (own.id IS NULL AND inherited.id IS NOT NULL AND win.ids <> inherited.ids)
	 ORDER BY n.name`

// v192Up is migration 192's apply function.
func v192Up(tx *sql.Tx) error {
	if !schema.TableExists(tx, "bin_loader_home_bin_types") {
		return nil
	}
	for _, q := range []string{
		`LOCK TABLE bin_loader_home_bin_types, node_bin_types, node_properties IN ACCESS EXCLUSIVE MODE`,
	} {
		if err := migrationExec(tx, "v192", q); err != nil {
			return err
		}
	}
	if err := v192RefuseDisagreements(tx); err != nil {
		return err
	}
	for _, q := range []string{
		// The windows whose node has no list, own or inherited, take the
		// window's. One that inherits an equal list takes nothing, and inherits.
		`INSERT INTO node_bin_types (node_id, bin_type_id)
		 SELECT t.position_node_id, t.bin_type_id FROM bin_loader_home_bin_types t
		  WHERE NOT EXISTS (SELECT 1 FROM node_bin_types x WHERE x.node_id = t.position_node_id)
		    AND NOT EXISTS (SELECT 1 FROM (` + v192EffectiveLists + `) e WHERE e.win = t.position_node_id)`,
		// Every window whose node now holds a list of its own holds it as the
		// list that applies; an inheriting one keeps its mode.
		`INSERT INTO node_properties (node_id, key, value)
		 SELECT DISTINCT t.position_node_id, 'bin_type_mode', 'specific' FROM bin_loader_home_bin_types t
		  WHERE EXISTS (SELECT 1 FROM node_bin_types x WHERE x.node_id = t.position_node_id)
		 ON CONFLICT (node_id, key) DO UPDATE SET value = 'specific', updated_at = NOW()`,
		`DROP TABLE bin_loader_home_bin_types`,
	} {
		if err := migrationExec(tx, "v192", q); err != nil {
			return err
		}
	}
	return nil
}

// v192RefuseDisagreements is v192's refusal: every window whose two lists
// differ, named, or nil when there is none.
func v192RefuseDisagreements(tx *sql.Tx) error {
	rows, err := tx.Query(v192Disagreements)
	if err != nil {
		return fmt.Errorf("v192: read the windows whose two carrier lists differ: %w", err)
	}
	defer rows.Close()
	var differ []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		differ = append(differ, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(differ) == 0 {
		return nil
	}
	return fmt.Errorf("v192: this release keeps one carrier list per loader window, its Allowed Bin Types, and "+
		"%d window(s) have two that differ: %s. Nothing was changed. On the release before this one, make each "+
		"window's two lists the same (the loader page's list, or the nodes page's Allowed Bin Types), "+
		"then install this release again", len(differ), strings.Join(differ, "; "))
}

// v192Verify is v192's post-condition: the table is gone. Catalog reads only.
func v192Verify(q schema.Querier) bool {
	return schema.TableAbsent(q, "bin_loader_home_bin_types")
}

// v192EffectiveLists is each loader window's node's Allowed Bin Types as
// GetEffectiveBinTypes reads them ('all' none; 'specific' its own; else the
// nearest node up its groups, itself first, that has any), one row a type.
const v192EffectiveLists = `
	WITH RECURSIVE up AS (
	  SELECT h.position_node_id AS win, n.id AS at, n.parent_id, 0 AS hop
	    FROM bin_loader_homes h JOIN nodes n ON n.id = h.position_node_id
	  UNION ALL
	  SELECT up.win, p.id, p.parent_id, up.hop + 1
	    FROM up JOIN nodes p ON p.id = up.parent_id
	   WHERE up.hop < 64),
	mode AS (
	  SELECT h.position_node_id AS win, COALESCE(p.value, '') AS mode
	    FROM bin_loader_homes h
	    LEFT JOIN node_properties p ON p.node_id = h.position_node_id AND p.key = 'bin_type_mode'),
	nearest AS (
	  SELECT DISTINCT ON (up.win) up.win, up.at
	    FROM up WHERE EXISTS (SELECT 1 FROM node_bin_types x WHERE x.node_id = up.at)
	   ORDER BY up.win, up.hop)
	SELECT m.win, x.bin_type_id
	  FROM mode m
	  JOIN LATERAL (
	    SELECT CASE WHEN m.mode = 'all' THEN NULL
	                WHEN m.mode = 'specific' THEN m.win
	                ELSE (SELECT nr.at FROM nearest nr WHERE nr.win = m.win) END AS src) s ON TRUE
	  JOIN node_bin_types x ON x.node_id = s.src`

// v192Down makes bin_loader_home_bin_types again as the baseline declared it
// and fills it with each loader window's node's Allowed Bin Types, so the
// release before this one reads, from both lists, the list this build read.
func v192Down(tx *sql.Tx) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS bin_loader_home_bin_types (
		    position_node_id bigint NOT NULL,
		    bin_type_id bigint NOT NULL,
		    CONSTRAINT bin_loader_home_bin_types_pkey PRIMARY KEY (position_node_id, bin_type_id),
		    CONSTRAINT bin_loader_home_bin_types_bin_type_id_fkey FOREIGN KEY (bin_type_id)
		        REFERENCES bin_types(id) ON DELETE CASCADE,
		    CONSTRAINT bin_loader_home_bin_types_position_node_id_fkey FOREIGN KEY (position_node_id)
		        REFERENCES bin_loader_homes(position_node_id) ON DELETE CASCADE)`,
		`COMMENT ON TABLE bin_loader_home_bin_types IS 'What each loader window can physically take (v75).'`,
		`INSERT INTO bin_loader_home_bin_types (position_node_id, bin_type_id) ` + v192EffectiveLists +
			` ON CONFLICT DO NOTHING`,
	} {
		if err := migrationExec(tx, "v192 down", q); err != nil {
			return err
		}
	}
	return nil
}
