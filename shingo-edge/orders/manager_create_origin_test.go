package orders

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// The tests in this file pin what an order this Edge authored records on its
// own row about the demand that asked for it (Origin), not only on the wire. A
// complex order is not projected back by Core, so without the row's columns its
// attribution would live on Core alone. The three doors are three signatures
// over one insert, so they run as one table.

// createDoor is one of the three ways this Edge brings an order row into
// existence, named by what a caller does.
type createDoor struct {
	name   string
	create func(t *testing.T, m *Manager, origin Origin) (int64, string)
}

func createDoors() []createDoor {
	return []createDoor{
		{
			name: "retrieve",
			create: func(t *testing.T, m *Manager, origin Origin) (int64, string) {
				t.Helper()
				o, err := m.CreateRetrieveOrder(RetrieveSpec{Empty: true, Quantity: 1, Delivery: "LINE-1",
					Source: "EMPTY-MARKET", Payload: "PART-A", Origin: origin})
				testutil.MustNoErr(t, err, "create retrieve order")
				return o.ID, o.UUID
			},
		},
		{
			name: "move",
			create: func(t *testing.T, m *Manager, origin Origin) (int64, string) {
				t.Helper()
				o, err := m.CreateMoveOrder(nil, 1, "HOLD-1", "LINE-1", false, origin)
				testutil.MustNoErr(t, err, "create move order")
				return o.ID, o.UUID
			},
		},
		{
			name: "complex",
			create: func(t *testing.T, m *Manager, origin Origin) (int64, string) {
				t.Helper()
				steps := []protocol.ComplexOrderStep{
					{Action: protocol.ActionPickup, Node: "LINE-1"},
					{Action: protocol.ActionDropoff, Node: "EMPTY-MARKET"},
				}
				o, err := m.CreateComplexOrder(nil, 1, "EMPTY-MARKET", "LINE-1", steps, origin)
				testutil.MustNoErr(t, err, "create complex order")
				return o.ID, o.UUID
			},
		},
	}
}

// TestCreate_AuthoredByIsEdgeOnEveryDoor pins the half that is already right.
// An order this Edge decided to create is labelled 'edge', which is the column
// default and what the board renders as no tag at all.
func TestCreate_AuthoredByIsEdgeOnEveryDoor(t *testing.T) {
	t.Parallel()
	for _, door := range createDoors() {
		t.Run(door.name, func(t *testing.T) {
			t.Parallel()
			db := testManagerDB(t)
			mgr := NewManager(db, testEmitter{}, "edge.station")

			id, _ := door.create(t, mgr, Attached("episode-authored-by"))

			row, err := db.GetOrder(id)
			testutil.MustNoErr(t, err, "read back")
			if row.AuthoredBy != "edge" {
				t.Errorf("authored_by = %q, want \"edge\" — this station created the order", row.AuthoredBy)
			}
		})
	}
}

// TestCreate_AttachedOriginOnTheRow pins the demand attribution an
// Attached order carries on its own row.
//
// The origin reaches the OrderRequest envelope on every one of these doors, so
// Core learns it. The assertion below is about the LOCAL row and nothing else.
func TestCreate_AttachedOriginOnTheRow(t *testing.T) {
	t.Parallel()
	const episode = "11111111-2222-3333-4444-555555555555"
	for _, door := range createDoors() {
		t.Run(door.name, func(t *testing.T) {
			t.Parallel()
			db := testManagerDB(t)
			mgr := NewManager(db, testEmitter{}, "edge.station")

			id, _ := door.create(t, mgr, Attached(episode))

			row, err := db.GetOrder(id)
			testutil.MustNoErr(t, err, "read back")
			if row.OriginID != episode {
				t.Errorf("origin_id = %q, want %q — the order was created to serve that episode", row.OriginID, episode)
			}
			if row.OriginClass != protocol.OriginClassAttached {
				t.Errorf("origin_class = %q, want %q", row.OriginClass, protocol.OriginClassAttached)
			}
		})
	}
}

// TestCreate_NoDemandOriginOnTheRow is the other constructor, and the one whose
// loss is the more expensive of the two.
//
// no_demand is an ANSWER: it says this order belongs to no demand episode by
// construction, and it is what keeps the orphan bucket meaning "should have had
// an episode and lost it". A row that stores blank for it is indistinguishable
// from a row whose attribution was dropped, which is the exact confusion the
// class was introduced to end.
func TestCreate_NoDemandOriginOnTheRow(t *testing.T) {
	t.Parallel()
	for _, door := range createDoors() {
		t.Run(door.name, func(t *testing.T) {
			t.Parallel()
			db := testManagerDB(t)
			mgr := NewManager(db, testEmitter{}, "edge.station")

			id, _ := door.create(t, mgr, NoDemand())

			row, err := db.GetOrder(id)
			testutil.MustNoErr(t, err, "read back")
			if row.OriginID != "" {
				t.Errorf("origin_id = %q, want \"\" — a no_demand order has no episode", row.OriginID)
			}
			if row.OriginClass != protocol.OriginClassNoDemand {
				t.Errorf("origin_class = %q, want %q — blank here is indistinguishable from a dropped attribution", row.OriginClass, protocol.OriginClassNoDemand)
			}
		})
	}
}
