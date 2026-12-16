package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"shingocore/store/bins"
)

// group_one_lane.go — a group whose only storage is one lane holds one bin
// type: a dig parks its blockers in another lane, and there is none, so a type
// standing behind another could not be dug for. The layout write asks it
// (WriteGroupLayout); the bin-type save asks it of the types it would leave
// (CheckOneLaneOneTypeWith).

// ErrOneLaneOneType is wrapped by OneLaneTypesError and OneLaneCartsError.
var ErrOneLaneOneType = errors.New("a group that is one lane holds one bin type")

// OneLaneTypesError refuses a one-lane group whose slots do not take exactly
// one bin type: Types is the codes they take; Any, that a slot takes any type.
type OneLaneTypesError struct {
	Lane  string
	Types []string
	Any   bool
}

func (e *OneLaneTypesError) Error() string {
	takes := strings.Join(e.Types, ", ")
	switch {
	case e.Any && takes == "":
		takes = "any bin type"
	case e.Any:
		takes += " and any bin type"
	}
	return fmt.Sprintf("lane %s takes %s: a group that is one lane holds one bin type", e.Lane, takes)
}

func (e *OneLaneTypesError) Unwrap() error { return ErrOneLaneOneType }

// OneLaneCartsError refuses a one-lane group holding carts of a type other
// than its one, named by label.
type OneLaneCartsError struct {
	Lane  string
	Type  string
	Carts []string
}

func (e *OneLaneCartsError) Error() string {
	return fmt.Sprintf("lane %s holds %s, not %s: a group that is one lane holds one bin type",
		e.Lane, strings.Join(e.Carts, ", "), e.Type)
}

func (e *OneLaneCartsError) Unwrap() error { return ErrOneLaneOneType }

// CheckOneLaneOneType asks the rule of the stored state.
// PIN: TestOneLaneOneType_TheRuleAndItsWords
func (db *DB) CheckOneLaneOneType(groupID int64) error {
	return oneLaneOneType(db.DB, groupID)
}

// OneLaneOneTypeTx is CheckOneLaneOneType inside a caller's transaction.
func OneLaneOneTypeTx(tx *sql.Tx, groupID int64) error {
	return oneLaneOneType(tx, groupID)
}

// CheckOneLaneOneTypeWith asks the rule as if the group's own bin-type rows
// were typeIDs with bin_type_mode "specific" (none: no rows), what the
// bin-type save would leave. It writes in a transaction it rolls back.
// PIN: TestOneLaneOneType_AProposedTypeSet
func (db *DB) CheckOneLaneOneTypeWith(groupID int64, typeIDs []int64) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("one lane, one type: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // always rolled back: nothing is written
	if _, err := tx.Exec(`DELETE FROM node_bin_types WHERE node_id = $1`, groupID); err != nil {
		return fmt.Errorf("one lane, one type: %w", err)
	}
	for _, id := range typeIDs {
		if _, err := tx.Exec(`INSERT INTO node_bin_types (node_id, bin_type_id) VALUES ($1, $2)
			ON CONFLICT DO NOTHING`, groupID, id); err != nil {
			return fmt.Errorf("one lane, one type: %w", err)
		}
	}
	if len(typeIDs) > 0 {
		if _, err := tx.Exec(`INSERT INTO node_properties (node_id, key, value) VALUES ($1, 'bin_type_mode', 'specific')
			ON CONFLICT (node_id, key) DO UPDATE SET value = 'specific'`, groupID); err != nil {
			return fmt.Errorf("one lane, one type: %w", err)
		}
	}
	return oneLaneOneType(tx, groupID)
}

// oneLaneOneType is the rule: a group with exactly one child, a LANE, takes
// exactly one bin type in every slot of that lane (the effective types,
// bins.EffectiveTypesCTE: a slot with no entry takes any), and holds no cart
// of another type there. A lane with no slots passes; any other shape passes.
func oneLaneOneType(q layoutQuerier, groupID int64) error {
	var (
		lanes, others int
		laneID        sql.NullInt64
		laneName      sql.NullString
	)
	if err := q.QueryRow(`SELECT COUNT(*) FILTER (WHERE nt.code = 'LANE'),
		       COUNT(*) FILTER (WHERE nt.code IS DISTINCT FROM 'LANE'),
		       MIN(c.id) FILTER (WHERE nt.code = 'LANE'),
		       MIN(c.name) FILTER (WHERE nt.code = 'LANE')
		  FROM nodes c LEFT JOIN node_types nt ON nt.id = c.node_type_id
		 WHERE c.parent_id = $1`, groupID).Scan(&lanes, &others, &laneID, &laneName); err != nil {
		return fmt.Errorf("one lane, one type: group %d: %w", groupID, err)
	}
	if lanes != 1 || others != 0 {
		return nil
	}
	rows, err := q.Query(`WITH RECURSIVE `+bins.EffectiveTypesCTE("lane_types", "n.parent_id = $1")+`
		SELECT n.id, COALESCE(bt.id, 0), COALESCE(bt.code, '')
		  FROM nodes n
		  LEFT JOIN lane_types s ON s.child = n.id
		  LEFT JOIN node_bin_types t ON t.node_id = s.at
		  LEFT JOIN bin_types bt ON bt.id = t.bin_type_id
		 WHERE n.parent_id = $1`, laneID.Int64)
	if err != nil {
		return fmt.Errorf("one lane, one type: lane %s: %w", laneName.String, err)
	}
	defer rows.Close()
	codes := map[string]int64{}
	anyType := false
	for rows.Next() {
		var (
			slot, typeID int64
			code         string
		)
		if err := rows.Scan(&slot, &typeID, &code); err != nil {
			return fmt.Errorf("one lane, one type: lane %s: %w", laneName.String, err)
		}
		if typeID == 0 {
			anyType = true
			continue
		}
		codes[code] = typeID
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("one lane, one type: lane %s: %w", laneName.String, err)
	}
	if len(codes) == 0 && !anyType {
		return nil // no slots
	}
	if anyType || len(codes) != 1 {
		names := make([]string, 0, len(codes))
		for c := range codes {
			names = append(names, c)
		}
		sort.Strings(names)
		return &OneLaneTypesError{Lane: laneName.String, Types: names, Any: anyType}
	}
	var code string
	var typeID int64
	for c, id := range codes {
		code, typeID = c, id
	}
	return oneLaneCarts(q, laneID.Int64, laneName.String, code, typeID)
}

// oneLaneCarts refuses the carts in the lane's slots of a type other than its one.
func oneLaneCarts(q layoutQuerier, laneID int64, lane, code string, typeID int64) error {
	rows, err := q.Query(`SELECT b.label FROM bins b JOIN nodes s ON s.id = b.node_id
		WHERE s.parent_id = $1 AND b.bin_type_id <> $2 ORDER BY b.label`, laneID, typeID)
	if err != nil {
		return fmt.Errorf("one lane, one type: lane %s carts: %w", lane, err)
	}
	defer rows.Close()
	var carts []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return fmt.Errorf("one lane, one type: lane %s carts: %w", lane, err)
		}
		carts = append(carts, label)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("one lane, one type: lane %s carts: %w", lane, err)
	}
	if len(carts) > 0 {
		return &OneLaneCartsError{Lane: lane, Type: code, Carts: carts}
	}
	return nil
}
