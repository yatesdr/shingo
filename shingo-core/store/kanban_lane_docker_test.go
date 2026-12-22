//go:build docker

package store_test

import (
	"fmt"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
)

// kanban_lane_docker_test.go — a kanban whose slots stand in a lane, asked of each read that
// says what a kanban's slots are or which of its carts leaves first.

// laneKanban is a kanban whose only storage is one lane: the group, its LANE, the lane's
// slots front (depth 1) to back, a level of one type, and one supported position, which is
// a source of the kanban's loop. No position hangs off the group itself, so a read that
// takes the group's direct children sees the LANE node and nothing else.
type laneKanban struct {
	db      *store.DB
	k       *nodes.Node
	lane    int64
	slots   []*nodes.Node
	typ     int64
	code    string
	support *nodes.Node
}

func newLaneKanban(t *testing.T, db *store.DB, name string, depth, want int) *laneKanban {
	t.Helper()
	gid := testdb.MarkedGroup(t, db, name)
	lane, err := db.AddLane(*gid, name+"-L")
	testutil.MustNoErr(t, err, "lane")
	r := &laneKanban{db: db, lane: lane, code: name + "-T"}
	for d := 1; d <= depth; d++ {
		depth := d
		s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", name, d), Enabled: true, ParentID: &lane, Depth: &depth}
		testutil.MustNoErr(t, db.CreateNode(s), "slot")
		r.slots = append(r.slots, s)
	}
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ($1) RETURNING id`, r.code).Scan(&r.typ), "type")
	r.support = &nodes.Node{Name: name + "-PRESS", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(r.support), "supported position")
	testutil.MustNoErr(t, db.SaveKanban(store.KanbanChange{NodeID: *gid, EnsureRow: true,
		Levels:   []store.KanbanLevelChange{{BinTypeID: r.typ, Want: &want}},
		Supports: &[]int64{r.support.ID}}, "test"), "the kanban")
	r.k, err = db.GetNode(*gid)
	testutil.MustNoErr(t, err, "the group")
	return r
}

// cart stands an empty of the kanban's type on slot i (0 the front), lifted onto it at lifted.
func (r *laneKanban) cart(t *testing.T, label string, i int, lifted time.Time) int64 {
	t.Helper()
	var id int64
	testutil.MustNoErr(t, r.db.QueryRow(`INSERT INTO bins (bin_type_id, label, node_id, status, last_lift_at)
		VALUES ($1, $2, $3, 'available', $4) RETURNING id`, r.typ, label, r.slots[i].ID, lifted).Scan(&id), "cart "+label)
	return id
}

// TestKanbanLane_ThePicturesSlots: the picture's slot count of a kanban whose slots stand in
// a lane and on two positions of its own, one disabled, is the lane's 4 slots and the enabled
// position. A count of its enabled direct children would be the LANE node and the position, 2.
func TestKanbanLane_ThePicturesSlots(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	r := newLaneKanban(t, db, "KLP", 4, 2)
	for _, enabled := range []bool{true, false} {
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: fmt.Sprintf("KLP-POS-%v", enabled), Enabled: enabled, ParentID: &r.k.ID}), "position")
	}
	rows, err := db.ListKanbanPicture([]int64{r.k.ID})
	testutil.MustNoErr(t, err, "the picture")
	if len(rows) != 1 {
		t.Fatalf("picture = %+v, want the one level", rows)
	}
	if rows[0].Slots != 5 {
		t.Errorf("slots = %d, want the lane's 4 and the enabled position", rows[0].Slots)
	}
}

// TestKanbanLane_TheDoorsFreeSlots: the door's free-slot count for a cart of the kanban's
// type pushed from its supported position, every slot of the lane empty and the back slot
// declaring another type: the lane's slots that admit it, 3. A count of the group's direct
// children would be 0 (the LANE node is synthetic, no slot), and a loop cart would never
// land at home.
func TestKanbanLane_TheDoorsFreeSlots(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	r := newLaneKanban(t, db, "KLD", 4, 2)
	var other int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ('KLD-OTHER') RETURNING id`).Scan(&other), "type")
	back := r.slots[len(r.slots)-1].ID
	testutil.MustNoErr(t, db.SetNodeProperty(back, "bin_type_mode", "specific"), "mode")
	testutil.MustNoErr(t, db.SetNodeBinTypes(back, []int64{other}), "the back slot's type")

	door, err := db.ReadKanbanDoor(r.k.ID, r.typ, r.support.Name, 0)
	testutil.MustNoErr(t, err, "the door")
	if door == nil || !door.Loop {
		t.Fatalf("door = %+v; a cart from the kanban's supported position is its loop's", door)
	}
	if door.Kanban.FreeSlots != 3 {
		t.Errorf("free slots = %d, want the 3 lane slots that admit the cart", door.Kanban.FreeSlots)
	}
}

// TestKanbanLane_ACartFromALaneSlot: a cart whose push names one of the kanban's lane slots
// as its source (a cancelled leg's return) is of the kanban's loop, as one from its own
// position is; one from a slot of another group is a stranger's and keeps the cap.
func TestKanbanLane_ACartFromALaneSlot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	r := newLaneKanban(t, db, "KLV", 3, 2)
	door, err := db.ReadKanbanDoor(r.k.ID, r.typ, r.slots[1].Name, 0)
	testutil.MustNoErr(t, err, "the door")
	if door == nil || !door.Loop {
		t.Errorf("door = %+v, want the loop's: the source is a slot of the kanban's lane", door)
	}
	other := newLaneKanban(t, db, "KLV2", 2, 1)
	door, err = db.ReadKanbanDoor(r.k.ID, r.typ, other.slots[0].Name, 0)
	testutil.MustNoErr(t, err, "the door")
	if door != nil {
		t.Errorf("door = %+v, want none: the source is another kanban's slot", door)
	}
}

// TestKanbanLane_TheSurplusOrder: the surplus arm's population in a lane packed from the
// back, as stores pack one (the deepest cart arrived first), beside a cart on a position of
// the group's own that arrived before them all. A cart a robot can lift now comes first,
// oldest first: the position's, then the lane's front cart; the two behind it follow, oldest
// first. Oldest arrival alone would put the lane's back cart, which cannot leave, second.
func TestKanbanLane_TheSurplusOrder(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	r := newLaneKanban(t, db, "KLS", 3, 1)
	pos := &nodes.Node{Name: "KLS-POS", Enabled: true, ParentID: &r.k.ID}
	testutil.MustNoErr(t, db.CreateNode(pos), "position")
	now := time.Now()
	var atPos int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, label, node_id, status, last_lift_at)
		VALUES ($1, 'KLS-ATPOS', $2, 'available', $3) RETURNING id`, r.typ, pos.ID, now.Add(-4*time.Hour)).Scan(&atPos), "cart on the position")
	back := r.cart(t, "KLS-BACK", 2, now.Add(-3*time.Hour))
	mid := r.cart(t, "KLS-MID", 1, now.Add(-2*time.Hour))
	front := r.cart(t, "KLS-FRONT", 0, now.Add(-1*time.Hour))
	carts, err := db.ListKanbanSurplus(r.k.ID, []string{r.code})
	testutil.MustNoErr(t, err, "the surplus")
	var got []int64
	for _, c := range carts {
		got = append(got, c.ID)
	}
	if want := []int64{atPos, front, back, mid}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("surplus = %v, want %v: the liftable carts oldest first, then the buried ones oldest first", got, want)
	}
}

// TestKanbanLane_TheLevelCountsEveryEmptyInTheLane: the level counts every empty standing in
// the lane, the two behind the front cart included: the keeper's count and the finder's count
// agree, and neither asks whether a cart can leave.
func TestKanbanLane_TheLevelCountsEveryEmptyInTheLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	r := newLaneKanban(t, db, "KLC", 4, 5)
	now := time.Now()
	for i := 0; i < 3; i++ {
		r.cart(t, fmt.Sprintf("KLC-C%d", i), i, now)
	}
	n, err := db.CountEmptyBinsOfTypeInGroup(r.code, r.k.ID, domain.Height{})
	testutil.MustNoErr(t, err, "the finder's count")
	if n != 3 {
		t.Errorf("the finder's count = %d, want every empty in the lane, 3", n)
	}
	counts, err := db.ReadKanbanCounts(t.Context(), []int64{r.k.ID})
	testutil.MustNoErr(t, err, "the keeper's read")
	levels, err := db.ListKanbanLevels(r.k.ID)
	testutil.MustNoErr(t, err, "the level")
	if len(levels) != 1 {
		t.Fatalf("levels = %+v", levels)
	}
	if got := counts.Level(levels[0], 0).Have.Resident; got != 3 {
		t.Errorf("the keeper's resident = %d, want every empty in the lane, 3", got)
	}
}
