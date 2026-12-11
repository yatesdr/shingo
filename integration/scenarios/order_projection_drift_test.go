//go:build docker

package scenarios

import (
	"database/sql"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/dispatch"
	coreorders "shingocore/store/orders"
	edgeharness "shingoedge/testharness"
)

// A field Core puts on an order projection must reach the Edge, or be named in
// knownDropped as dropped on purpose. protocol.OrderProjection is written by
// dispatch.ProjectionFor on one side of the module boundary and read by
// engine.ApplyOrderProjection on the other; a field Core copies that the Edge's
// ProjectionRow or its INSERT never takes is dropped in silence while both
// sides compile. So this projects a real Core order through ProjectionFor,
// applies it to a real Edge database, reads the stored row back and looks for
// each field's value, rather than keeping a declared list of consumed fields.
// It lives in integration/ because only this module imports both sides.

// knownDropped names every projection field the Edge deliberately does not
// store, with the reason; a field not in it must survive the round trip.
// Adding to it is a decision someone types a reason for, and an entry whose
// field the Edge comes to store fails
// TestOrderProjection_KnownDroppedAreStillDropped. It is empty: the Edge
// stores every field the projection carries.
var knownDropped = map[string]string{}

// TestOrderProjection_NoFieldDropsSilently fails on any projection field,
// outside knownDropped, whose value is in no column of the Edge's stored row.
// Its fixture gives every field a non-zero value and fails first on one left
// at zero, so a new field on OrderProjection is named here before anyone
// argues whether the Edge stores it.
//
// Scar: payload_desc was on the wire and dropped at the Edge for its whole
// life, until someone read both files side by side.
func TestOrderProjection_NoFieldDropsSilently(t *testing.T) {
	t.Parallel()
	// A distinct sentinel per field the type allows (Status and OrderType carry
	// real values), so "did this value arrive" is not answered by accident from
	// a neighbouring column.
	order := &coreorders.Order{
		EdgeUUID:     "mg1c-drift-uuid",
		OrderType:    dispatch.OrderTypeRetrieveEmpty,
		Status:       "queued",
		StationUID:   "mg1c-drift-station",
		Quantity:     4242,
		SourceNode:   "MG1C-DRIFT-SOURCE",
		DeliveryNode: "MG1C-DRIFT-DELIVERY",
		PayloadCode:  "MG1C-DRIFT-PAYLOAD",
		PayloadDesc:  "MG1C-DRIFT-DESC",
		OriginID:     "11111111-2222-3333-4444-555555555555",
		OriginClass:  "MG1C-DRIFT-CLASS",
		QueueReason:  "MG1C-DRIFT-REASON",
		QueueCode:    "MG1C-DRIFT-CODE",
		Version:      9137,
	}

	proj := dispatch.ProjectionFor(order)

	// The fixture check first: a field left at zero would "arrive" trivially or
	// fail for the wrong reason, so every field must be non-zero here. This is
	// what names a new field on OrderProjection.
	v := reflect.ValueOf(proj)
	typ := v.Type()
	var unset []string
	for i := 0; i < typ.NumField(); i++ {
		if v.Field(i).IsZero() {
			unset = append(unset, typ.Field(i).Name)
		}
	}
	if len(unset) > 0 {
		sort.Strings(unset)
		t.Fatalf(`projection fixture leaves %v at the zero value.

A new field was added to protocol.OrderProjection (or to dispatch.ProjectionFor)
and this fixture was not updated. Give it a distinctive non-zero value above,
then this test will tell you whether the Edge actually stores it.`, unset)
	}

	// The real applier, against a real Edge.
	edge := edgeharness.NewEdge(t, "mg1c-drift-station")
	if _, err := edge.Engine.ApplyOrderProjection(proj); err != nil {
		t.Fatalf("ApplyOrderProjection: %v", err)
	}

	stored := readOrderRow(t, edge.DB.DB, proj.OrderUUID)

	var lost []string
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if _, ok := knownDropped[name]; ok {
			continue
		}
		if !valueLandedInRow(v.Field(i), stored) {
			lost = append(lost, name)
		}
	}

	if len(lost) > 0 {
		sort.Strings(lost)
		t.Errorf(`projection field(s) %v never reached the Edge.

Core's dispatch.ProjectionFor puts these on the wire and nothing on the Edge
stores them. Fix one of:

  - shingo-edge/engine/order_projection.go   copy the field onto ProjectionRow
  - shingo-edge/store/orders/orders.go       add it to ProjectionRow, the INSERT
                                             column list, AND the DO UPDATE SET
  - shingo-edge/store/ migrations            add the column

or, if the drop is deliberate, add it to knownDropped in this file WITH THE
REASON. Silence is the one option this test removes.

stored row was: %v`, lost, stored)
	}
}

// TestOrderProjection_KnownDroppedAreStillDropped is the other direction: it
// fails on a knownDropped entry whose field the Edge now stores, so the map
// cannot rot into a list of things that used to be true. With the map empty it
// skips.
func TestOrderProjection_KnownDroppedAreStillDropped(t *testing.T) {
	t.Parallel()
	if len(knownDropped) == 0 {
		t.Skip("knownDropped exempts no field: there is no exemption to check")
	}
	order := &coreorders.Order{
		EdgeUUID:     "mg1c-drift-known-uuid",
		OrderType:    dispatch.OrderTypeRetrieveEmpty,
		Status:       "queued",
		StationUID:   "mg1c-drift-station",
		Quantity:     4243,
		SourceNode:   "MG1C-KNOWN-SOURCE",
		DeliveryNode: "MG1C-KNOWN-DELIVERY",
		PayloadCode:  "MG1C-KNOWN-PAYLOAD",
		PayloadDesc:  "MG1C-KNOWN-DESC",
		OriginID:     "99999999-8888-7777-6666-555555555555",
		OriginClass:  "MG1C-KNOWN-CLASS",
		QueueReason:  "MG1C-KNOWN-REASON",
		QueueCode:    "MG1C-KNOWN-CODE",
		Version:      9138,
	}
	proj := dispatch.ProjectionFor(order)

	edge := edgeharness.NewEdge(t, "mg1c-drift-station")
	if _, err := edge.Engine.ApplyOrderProjection(proj); err != nil {
		t.Fatalf("ApplyOrderProjection: %v", err)
	}
	stored := readOrderRow(t, edge.DB.DB, proj.OrderUUID)

	v := reflect.ValueOf(proj)
	typ := v.Type()
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		reason, exempt := knownDropped[name]
		if !exempt {
			continue
		}
		if valueLandedInRow(v.Field(i), stored) {
			t.Errorf(`projection field %q IS stored on the Edge now, but knownDropped still exempts it:

    %s

Delete the entry — the exemption has been earned out.`, name, reason)
		}
	}
}

// readOrderRow reads the Edge's whole orders row for a uuid as column → text.
// SELECT *, deliberately: a check that named the columns would go stale in the
// same way the applier did.
func readOrderRow(t *testing.T, db *sql.DB, uuid string) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM orders WHERE uuid = ?`, uuid)
	testutil.MustNoErr(t, err, "read stored order")
	defer rows.Close()
	cols, err := rows.Columns()
	testutil.MustNoErr(t, err, "columns")
	if !rows.Next() {
		t.Fatalf("no Edge orders row for uuid %s — the projection did not create one", uuid)
	}
	cells := make([]any, len(cols))
	for i := range cells {
		cells[i] = new(sql.NullString)
	}
	testutil.MustNoErr(t, rows.Scan(cells...), "scan stored order")
	out := make(map[string]string, len(cols))
	for i, c := range cols {
		if ns := cells[i].(*sql.NullString); ns.Valid {
			out[c] = ns.String
		}
	}
	testutil.MustNoErr(t, rows.Err(), "rows")
	return out
}

// valueLandedInRow reports whether a projection field's value appears in any
// column of the stored row: by value, not column name, as the Edge names its
// columns as it likes (RetrieveEmpty lives in retrieve_empty, the delivery
// node is also resolved into process_node_id). A bool can match another
// boolean column by coincidence: the fixture's strings are sentinels but for
// Status and OrderType, and its ints are values no other column holds, so
// RetrieveEmpty alone is matched by shape. Know that before trusting a pass on
// a new bool.
func valueLandedInRow(field reflect.Value, row map[string]string) bool {
	var want []string
	switch field.Kind() {
	case reflect.Bool:
		if field.Bool() {
			want = []string{"1", "true"}
		} else {
			want = []string{"0", "false"}
		}
	case reflect.Int, reflect.Int64:
		want = []string{fmt.Sprintf("%d", field.Int())}
	default:
		want = []string{fmt.Sprintf("%v", field.Interface())}
	}
	for _, cell := range row {
		for _, w := range want {
			if strings.EqualFold(cell, w) {
				return true
			}
		}
	}
	return false
}
