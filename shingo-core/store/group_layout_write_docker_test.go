//go:build docker

package store_test

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// layoutFixture is a group G (marked, so it may hold lanes) with a direct
// node, a lane of two slots, an empty lane and a loose node; and a second
// group H with a lane of three slots. Names are prefixed by the test.
type layoutFixture struct {
	db *store.DB
	id map[string]int64
}

func newLayoutFixture(t *testing.T, prefix string) *layoutFixture {
	t.Helper()
	db := testdb.Open(t)
	f := &layoutFixture{db: db, id: map[string]int64{}}
	f.id["G"] = *testdb.MarkedGroup(t, db, prefix+"-G")
	f.id["H"] = *testdb.MarkedGroup(t, db, prefix+"-H")
	lane := func(key, group string) {
		t.Helper()
		id, err := db.AddLane(f.id[group], prefix+"-"+key)
		testutil.MustNoErr(t, err, "lane "+key)
		f.id[key] = id
	}
	node := func(key, parent string, depth int) {
		t.Helper()
		n := &nodes.Node{Name: prefix + "-" + key, Enabled: true}
		if parent != "" {
			p := f.id[parent]
			n.ParentID = &p
		}
		if depth > 0 {
			n.Depth = &depth
		}
		testutil.MustNoErr(t, db.CreateNode(n), "node "+key)
		f.id[key] = n.ID
	}
	node("A", "G", 1)
	node("U", "G", 1)
	lane("L1", "G")
	node("S1", "L1", 1)
	node("S2", "L1", 2)
	lane("L2", "G")
	node("B", "", 0)
	lane("HL", "H")
	node("X", "HL", 1)
	node("Y", "HL", 2)
	node("Z", "HL", 3)
	return f
}

// place is a node's parent (by fixture key, or the name for a made lane,
// "" for none) and depth (0 for none).
func (f *layoutFixture) place(t *testing.T, key string) (string, int) {
	t.Helper()
	var parent sql.NullString
	var depth sql.NullInt64
	testutil.MustNoErr(t, f.db.QueryRow(`SELECT p.name, n.depth FROM nodes n LEFT JOIN nodes p ON p.id = n.parent_id
		WHERE n.id = $1`, f.id[key]).Scan(&parent, &depth), "place of "+key)
	return parent.String, int(depth.Int64)
}

// layoutBinType makes a bin type and returns its id.
func layoutBinType(t *testing.T, db *store.DB, code string) int64 {
	t.Helper()
	bt := &bins.BinType{Code: code}
	testutil.MustNoErr(t, db.CreateBinType(bt), "bin type "+code)
	return bt.ID
}

func (f *layoutFixture) version(t *testing.T) string {
	t.Helper()
	v, err := f.db.GroupLayoutVersion(f.id["G"])
	testutil.MustNoErr(t, err, "GroupLayoutVersion")
	return v
}

// reorder gives a lane's slots depths 1..n in the order given, in one
// transaction: another writer's edit, which the layout write must notice. The
// lane's depth rule is checked at commit, so a swap passes.
func (f *layoutFixture) reorder(slots ...int64) error {
	tx, err := f.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	for i, id := range slots {
		if _, err := tx.Exec(`UPDATE nodes SET depth = $2, updated_at = NOW() WHERE id = $1`, id, i+1); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TestWriteGroupLayout_TheWholeLayoutInOneTransaction: one write moves a
// loose node in, reorders a lane and renames it, takes a slot from another
// group's lane (which is renumbered), makes a lane, leaves a node of the
// group out (unparented) and an empty lane out (removed), and writes the
// waiting spots. No LANE's own depth is written. The caller's check sees the
// change before commit.
func TestWriteGroupLayout_TheWholeLayoutInOneTransaction(t *testing.T) {
	t.Parallel()
	f := newLayoutFixture(t, "LW")
	var seen *store.LayoutChange
	c, err := f.db.WriteGroupLayout(store.GroupLayoutWrite{
		GroupID: f.id["G"],
		Was:     f.version(t),
		Direct:  []int64{f.id["B"]},
		Lanes: []store.LayoutLane{
			{ID: f.id["L1"], Name: "LW-L1-RENAMED", Slots: []int64{f.id["S2"], f.id["S1"], f.id["X"]}},
			{Name: "LW-NEW", Slots: []int64{f.id["A"]}},
		},
		WaitPoints: []string{"LW-SPOT-1", " ", "LW-SPOT-2"},
	}, func(tx *sql.Tx, c *store.LayoutChange) error {
		seen = c
		var n int
		return tx.QueryRow(`SELECT count(*) FROM nodes WHERE name = 'LW-NEW'`).Scan(&n)
	})
	testutil.MustNoErr(t, err, "WriteGroupLayout")
	if seen != c {
		t.Error("the check was not handed the change the write returned")
	}
	for _, w := range []struct {
		key, parent string
		depth       int
	}{
		{"B", "LW-G", 1},
		{"S2", "LW-L1-RENAMED", 1},
		{"S1", "LW-L1-RENAMED", 2},
		{"X", "LW-L1-RENAMED", 3},
		{"A", "LW-NEW", 1},
		{"U", "", 0},
		{"Y", "LW-HL", 1},
		{"Z", "LW-HL", 2},
		{"L1", "LW-G", 0},
	} {
		if p, d := f.place(t, w.key); p != w.parent || d != w.depth {
			t.Errorf("%s: in %q at %d, want in %q at %d", w.key, p, d, w.parent, w.depth)
		}
	}
	var made sql.NullInt64
	testutil.MustNoErr(t, f.db.QueryRow(`SELECT depth FROM nodes WHERE name = 'LW-NEW'`).Scan(&made), "made lane")
	if made.Valid {
		t.Errorf("the made lane has depth %d, want none", made.Int64)
	}
	var left int
	testutil.MustNoErr(t, f.db.QueryRow(`SELECT count(*) FROM nodes WHERE name = 'LW-L2'`).Scan(&left), "count LW-L2")
	if left != 0 {
		t.Error("the unlisted empty lane LW-L2 is still there")
	}
	if got := f.db.GetNodeProperty(f.id["G"], nodes.PropGroupWaitPoints); got != "LW-SPOT-1,LW-SPOT-2" {
		t.Errorf("wait points = %q, want LW-SPOT-1,LW-SPOT-2", got)
	}
	if len(c.LanesMade) != 1 || !reflect.DeepEqual(c.LanesRemoved, []int64{f.id["L2"]}) ||
		!reflect.DeepEqual(c.FromGroups, []int64{f.id["H"]}) || !reflect.DeepEqual(c.Unparented, []int64{f.id["U"]}) {
		t.Errorf("change = %+v, want one lane made, L2 removed, from H, U unparented", c)
	}
	adopted := map[int64]bool{}
	for _, id := range c.Adopted {
		adopted[id] = true
	}
	if !adopted[f.id["B"]] || !adopted[f.id["X"]] || !adopted[f.id["A"]] || adopted[f.id["S1"]] {
		t.Errorf("adopted = %v, want B, X and A and not S1 (its lane is unchanged)", c.Adopted)
	}
}

// TestWriteGroupLayout_AConcurrentEditIsRefused: a write whose Was is not the
// stored version is refused and writes nothing.
func TestWriteGroupLayout_AConcurrentEditIsRefused(t *testing.T) {
	t.Parallel()
	f := newLayoutFixture(t, "LC")
	was := f.version(t)
	testutil.MustNoErr(t, f.reorder(f.id["S2"], f.id["S1"]), "someone else reorders")
	_, err := f.db.WriteGroupLayout(store.GroupLayoutWrite{
		GroupID: f.id["G"], Was: was, Direct: []int64{f.id["A"], f.id["U"], f.id["B"]},
		Lanes:      []store.LayoutLane{{ID: f.id["L1"], Name: "LC-L1", Slots: []int64{f.id["S1"], f.id["S2"]}}, {ID: f.id["L2"], Name: "LC-L2"}},
		WaitPoints: []string{"LC-G-WAIT"},
	}, nil)
	if !errors.Is(err, store.ErrLayoutChanged) {
		t.Fatalf("err = %v, want ErrLayoutChanged", err)
	}
	if p, d := f.place(t, "B"); p != "" || d != 0 {
		t.Errorf("the refused write moved B into %q at %d", p, d)
	}
	if _, d := f.place(t, "S2"); d != 1 {
		t.Errorf("S2 at %d, want the other edit's 1", d)
	}
}

// TestGroupLayoutVersion_MovesWithTheLayoutOnly: the version changes with a
// slot's depth, a lane's name, a node joining, and the waiting spots; not with
// a bin arriving or another group's change.
func TestGroupLayoutVersion_MovesWithTheLayoutOnly(t *testing.T) {
	t.Parallel()
	f := newLayoutFixture(t, "LV")
	v := f.version(t)
	testdb.CreateBinAtNode(t, f.db, "PART-A", f.id["S1"], "LV-BIN")
	testutil.MustNoErr(t, f.reorder(f.id["Z"], f.id["Y"], f.id["X"]), "H's lane")
	if got := f.version(t); got != v {
		t.Fatalf("a bin and another group's reorder moved the version")
	}
	for _, change := range []struct {
		what string
		do   func() error
	}{
		{"a slot's depth", func() error { return f.reorder(f.id["S2"], f.id["S1"]) }},
		{"a lane's name", func() error {
			_, err := f.db.Exec(`UPDATE nodes SET name = 'LV-L1-NEW' WHERE id = $1`, f.id["L1"])
			return err
		}},
		{"a node joining", func() error { return f.db.SetNodeParent(f.id["B"], f.id["G"]) }},
		{"the waiting spots", func() error { return f.db.SetNodeProperty(f.id["G"], nodes.PropGroupWaitPoints, "LV-OTHER") }},
	} {
		testutil.MustNoErr(t, change.do(), change.what)
		got := f.version(t)
		if got == v {
			t.Errorf("%s did not move the version", change.what)
		}
		v = got
	}
}

// TestWriteGroupLayout_RefusesAndWritesNothing: each body the store refuses,
// with the error a door maps; the version stands after each.
func TestWriteGroupLayout_RefusesAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newLayoutFixture(t, "LR")
	_, err := f.db.CreateNodeGroup("LR-OTHER")
	testutil.MustNoErr(t, err, "other group")
	other, err := f.db.GetNodeByName("LR-OTHER")
	testutil.MustNoErr(t, err, "read other group")
	testutil.MustNoErr(t, f.db.SetNodeProperty(other.ID, nodes.PropGroupWaitPoints, "LR-THEIRS"), "their spot")
	bt := layoutBinType(t, f.db, "LR-TYPE")
	keep := func(w store.GroupLayoutWrite) store.GroupLayoutWrite {
		if w.Lanes == nil {
			w.Lanes = []store.LayoutLane{{ID: f.id["L1"], Name: "LR-L1", Slots: []int64{f.id["S1"], f.id["S2"]}}, {ID: f.id["L2"], Name: "LR-L2"}}
		}
		if w.WaitPoints == nil {
			w.WaitPoints = []string{"LR-G-WAIT"}
		}
		if w.Direct == nil {
			w.Direct = []int64{f.id["A"], f.id["U"]}
		}
		return w
	}
	invalid := func(err error) bool { return errors.Is(err, store.ErrLayoutInvalid) }
	failCheck := errors.New("a bound order")
	for _, c := range []struct {
		what  string
		w     store.GroupLayoutWrite
		check store.LayoutCheck
		is    func(error) bool
	}{
		{"an id twice", keep(store.GroupLayoutWrite{Direct: []int64{f.id["A"], f.id["U"], f.id["A"]}}), nil, invalid},
		{"an unknown id", keep(store.GroupLayoutWrite{Direct: []int64{f.id["A"], f.id["U"], 999999}}), nil, invalid},
		{"a lane as a slot", keep(store.GroupLayoutWrite{Direct: []int64{f.id["A"], f.id["U"], f.id["HL"]}}), nil, invalid},
		{"the group itself", keep(store.GroupLayoutWrite{Direct: []int64{f.id["A"], f.id["U"], f.id["G"]}}), nil, invalid},
		{"another group's lane", keep(store.GroupLayoutWrite{Lanes: []store.LayoutLane{{ID: f.id["HL"], Name: "LR-HL"}}}), nil, invalid},
		{"a lane name taken", keep(store.GroupLayoutWrite{Lanes: []store.LayoutLane{{Name: "LR-B"}}}), nil, invalid},
		{"a blank lane name", keep(store.GroupLayoutWrite{Lanes: []store.LayoutLane{{Name: "  "}}}), nil,
			func(err error) bool { return errors.Is(err, nodes.ErrNameBlank) }},
		{"a bin type for two lanes", keep(store.GroupLayoutWrite{BinTypeID: &bt}), nil, invalid},
		{"lanes and no spot", keep(store.GroupLayoutWrite{WaitPoints: []string{" "}}), nil,
			func(err error) bool { return errors.Is(err, nodes.ErrLaneUnmarked) }},
		{"another group's spot", keep(store.GroupLayoutWrite{WaitPoints: []string{"LR-THEIRS"}}), nil,
			func(err error) bool {
				var taken *store.WaitPointTakenError
				return errors.As(err, &taken) && strings.Contains(err.Error(), "LR-OTHER")
			}},
		{"the caller's check", keep(store.GroupLayoutWrite{Direct: []int64{f.id["A"], f.id["U"], f.id["B"]}}),
			func(*sql.Tx, *store.LayoutChange) error { return failCheck },
			func(err error) bool { return errors.Is(err, failCheck) }},
	} {
		v := f.version(t)
		c.w.GroupID, c.w.Was = f.id["G"], v
		_, err := f.db.WriteGroupLayout(c.w, c.check)
		if err == nil || !c.is(err) {
			t.Errorf("%s: err = %v, want its refusal", c.what, err)
		}
		if got := f.version(t); got != v {
			t.Errorf("%s: the refused write changed the layout", c.what)
		}
	}
	if p, _ := f.place(t, "B"); p != "" {
		t.Errorf("a refused write left B in %q", p)
	}
}

// TestWriteGroupLayout_AKeptLaneStays: a lane a kept row names (a bin at the
// lane node itself) is not removed: the refusal names it, and nothing moves.
func TestWriteGroupLayout_AKeptLaneStays(t *testing.T) {
	t.Parallel()
	f := newLayoutFixture(t, "LK")
	testdb.CreateBinAtNode(t, f.db, "PART-A", f.id["L2"], "LK-AT-THE-LANE")
	_, err := f.db.WriteGroupLayout(store.GroupLayoutWrite{
		GroupID: f.id["G"], Was: f.version(t), Direct: []int64{f.id["A"], f.id["U"], f.id["B"]},
		Lanes:      []store.LayoutLane{{ID: f.id["L1"], Name: "LK-L1", Slots: []int64{f.id["S1"], f.id["S2"]}}},
		WaitPoints: []string{"LK-G-WAIT"},
	}, nil)
	var kept *nodes.NodeKeptError
	if !errors.As(err, &kept) || kept.Node != "LK-L2" {
		t.Fatalf("err = %v, want the lane LK-L2 kept", err)
	}
	if p, _ := f.place(t, "B"); p != "" {
		t.Errorf("the refused write left B in %q", p)
	}
}

// TestOneLaneOneType_TheRuleAndItsWords: a group whose only storage is one
// lane takes exactly one bin type and holds no cart of another; the refusals
// name the lane, the types, the carts. Two lanes, or a lane and a direct node,
// is not the shape.
func TestOneLaneOneType_TheRuleAndItsWords(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	g := *testdb.MarkedGroup(t, db, "OL-G")
	lane, err := db.AddLane(g, "OL-LANE")
	testutil.MustNoErr(t, err, "lane")
	var slots []int64
	for i, name := range []string{"OL-S1", "OL-S2"} {
		d := i + 1
		n := &nodes.Node{Name: name, Enabled: true, ParentID: &lane, Depth: &d}
		testutil.MustNoErr(t, db.CreateNode(n), name)
		slots = append(slots, n.ID)
	}
	a, b := layoutBinType(t, db, "OL-A"), layoutBinType(t, db, "OL-B")

	err = db.CheckOneLaneOneType(g)
	var types *store.OneLaneTypesError
	if !errors.As(err, &types) || !types.Any || !strings.Contains(err.Error(), "OL-LANE") {
		t.Fatalf("no types anywhere: err = %v, want the lane named as taking any type", err)
	}
	testutil.MustNoErr(t, db.SetNodeBinTypes(g, []int64{a, b}), "two types")
	err = db.CheckOneLaneOneType(g)
	if !errors.As(err, &types) || !reflect.DeepEqual(types.Types, []string{"OL-A", "OL-B"}) {
		t.Fatalf("two types: err = %v, want OL-A and OL-B named", err)
	}
	testutil.MustNoErr(t, db.SetNodeBinTypes(g, []int64{a}), "one type")
	testutil.MustNoErr(t, db.CheckOneLaneOneType(g), "one type, no carts")
	_, err = db.Exec(`INSERT INTO bins (bin_type_id, label, node_id, status) VALUES ($1, 'OL-CART-B', $2, 'available')`, b, slots[1])
	testutil.MustNoErr(t, err, "a cart of the other type")
	err = db.CheckOneLaneOneType(g)
	var carts *store.OneLaneCartsError
	if !errors.As(err, &carts) || !reflect.DeepEqual(carts.Carts, []string{"OL-CART-B"}) || !errors.Is(err, store.ErrOneLaneOneType) {
		t.Fatalf("a cart of another type: err = %v, want OL-CART-B named", err)
	}
	second, err := db.AddLane(g, "OL-LANE-2")
	testutil.MustNoErr(t, err, "a second lane")
	testutil.MustNoErr(t, db.CheckOneLaneOneType(g), "two lanes are not the shape")
	_, err = db.Exec(`DELETE FROM nodes WHERE id = $1`, second)
	testutil.MustNoErr(t, err, "the second lane goes")
	if err := db.CheckOneLaneOneType(g); err == nil {
		t.Fatal("one lane again, and the cart passes")
	}
}

// TestOneLaneOneType_AProposedTypeSet: the bin-type save's question, asked of
// the types it would leave, answered with nothing written; and the layout
// write's one type makes a one-lane group pass.
func TestOneLaneOneType_AProposedTypeSet(t *testing.T) {
	t.Parallel()
	f := newLayoutFixture(t, "LT")
	a, b := layoutBinType(t, f.db, "LT-A"), layoutBinType(t, f.db, "LT-B")
	// G as one lane: L1 with its slots; A, U and L2 go.
	w := store.GroupLayoutWrite{
		GroupID: f.id["G"], Was: f.version(t),
		Lanes:      []store.LayoutLane{{ID: f.id["L1"], Name: "LT-L1", Slots: []int64{f.id["S1"], f.id["S2"]}}},
		WaitPoints: []string{"LT-G-WAIT"},
	}
	if _, err := f.db.WriteGroupLayout(w, nil); !errors.Is(err, store.ErrOneLaneOneType) {
		t.Fatalf("one lane and no type: err = %v, want ErrOneLaneOneType", err)
	}
	w.BinTypeID = &a
	_, err := f.db.WriteGroupLayout(w, nil)
	testutil.MustNoErr(t, err, "one lane, one type")
	if got := f.db.GetNodeProperty(f.id["G"], "bin_type_mode"); got != "specific" {
		t.Errorf("bin_type_mode = %q, want specific", got)
	}
	if err := f.db.CheckOneLaneOneTypeWith(f.id["G"], []int64{a, b}); !errors.Is(err, store.ErrOneLaneOneType) {
		t.Errorf("proposed two types: err = %v, want ErrOneLaneOneType", err)
	}
	testutil.MustNoErr(t, f.db.CheckOneLaneOneTypeWith(f.id["G"], []int64{b}), "proposed one other type")
	got, err := f.db.ListBinTypesForNode(f.id["G"])
	testutil.MustNoErr(t, err, "stored types")
	if len(got) != 1 || got[0].ID != a {
		t.Errorf("the proposal wrote: stored types %v, want only LT-A", got)
	}
}

// TestWriteGroupLayout_TakesTheLanesLocks: the write takes the advisory lock
// (reservations.LockLanesTx) of each lane it changes, the group's own lane and
// another group's lane it takes a slot from: while another transaction holds
// one, the write is seen waiting on it, and it finishes once the lock goes.
func TestWriteGroupLayout_TakesTheLanesLocks(t *testing.T) {
	t.Parallel()
	for _, lane := range []string{"L1", "HL"} {
		t.Run(lane, func(t *testing.T) {
			t.Parallel()
			prefix := "LL" + lane
			f := newLayoutFixture(t, prefix)
			w := store.GroupLayoutWrite{
				GroupID: f.id["G"], Was: f.version(t), Direct: []int64{f.id["A"], f.id["U"]},
				Lanes: []store.LayoutLane{
					{ID: f.id["L1"], Name: prefix + "-L1", Slots: []int64{f.id["S1"], f.id["S2"], f.id["X"]}},
					{ID: f.id["L2"], Name: prefix + "-L2"},
				},
				WaitPoints: []string{prefix + "-G-WAIT"},
			}
			hold, err := f.db.Begin()
			testutil.MustNoErr(t, err, "begin the holder")
			defer hold.Rollback() //nolint:errcheck
			testutil.MustNoErr(t, reservations.LockLanesTx(hold, f.id[lane]), "hold the lane")
			done := make(chan error, 1)
			go func() {
				_, err := f.db.WriteGroupLayout(w, nil)
				done <- err
			}()
			waiting := func() bool {
				var n int
				testutil.MustNoErr(t, f.db.QueryRow(`SELECT count(*) FROM pg_locks
					WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
					  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
					  AND classid::bigint = 0 AND objid::bigint = $1`, f.id[lane]).Scan(&n), "read pg_locks")
				return n > 0
			}
			deadline := time.Now().Add(10 * time.Second)
			for !waiting() {
				select {
				case err := <-done:
					t.Fatalf("the write finished (err %v) while lane %s's lock was held", err, lane)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("the write was never seen waiting on lane %s's lock", lane)
				}
				time.Sleep(20 * time.Millisecond)
			}
			testutil.MustNoErr(t, hold.Rollback(), "let the lane go")
			testutil.MustNoErr(t, <-done, "the write once the lane's lock went")
			if p, d := f.place(t, "X"); p != prefix+"-L1" || d != 3 {
				t.Errorf("X in %q at %d, want the back of %s-L1", p, d, prefix)
			}
		})
	}
}

// TestConfirmReleaseDrop_ASlotAnotherGroupTookIsRefused: H's release pass read
// a slot (X in H's lane, or a flat child of H) and chose it; G's layout write
// took it before the release hand ran. The hand refuses with
// ErrReleaseSlotMoved and writes nothing: the slot is unclaimed and the order
// holds no row. The pass holds only H's lane gate, so this re-read is all that
// stands between the two.
func TestConfirmReleaseDrop_ASlotAnotherGroupTookIsRefused(t *testing.T) {
	t.Parallel()
	for _, flat := range []bool{false, true} {
		prefix := "RSL"
		if flat {
			prefix = "RSF"
		}
		t.Run(prefix, func(t *testing.T) {
			t.Parallel()
			f := newLayoutFixture(t, prefix)
			key, laneID := "X", f.id["HL"]
			direct := []int64{f.id["A"], f.id["U"]}
			slots := []int64{f.id["S1"], f.id["S2"]}
			if flat {
				h, depth := f.id["H"], 1
				n := &nodes.Node{Name: prefix + "-HF", Enabled: true, ParentID: &h, Depth: &depth}
				testutil.MustNoErr(t, f.db.CreateNode(n), "H's flat child")
				f.id["HF"] = n.ID
				key, laneID = "HF", 0
				direct = append(direct, n.ID)
			} else {
				slots = append(slots, f.id["X"])
			}
			chosen, err := f.db.GetNode(f.id[key])
			testutil.MustNoErr(t, err, "the pass's read of the chosen slot")
			order := testdb.CreateOrder(t, f.db, func(o *orders.Order) { o.Status = protocol.StatusStaged })

			_, err = f.db.WriteGroupLayout(store.GroupLayoutWrite{
				GroupID: f.id["G"], Was: f.version(t), Direct: direct,
				Lanes: []store.LayoutLane{
					{ID: f.id["L1"], Name: prefix + "-L1", Slots: slots},
					{ID: f.id["L2"], Name: prefix + "-L2"},
				},
				WaitPoints: []string{prefix + "-G-WAIT"},
			}, nil)
			testutil.MustNoErr(t, err, "G's write takes the slot")

			if _, err := f.db.ConfirmReleaseDrop(laneID, chosen, order.ID, 0, nil); !errors.Is(err, store.ErrReleaseSlotMoved) {
				t.Fatalf("the release hand on %s after G took it: err %v, want ErrReleaseSlotMoved", chosen.Name, err)
			}
			var claimed sql.NullInt64
			var held int
			testutil.MustNoErr(t, f.db.QueryRow(`SELECT claimed_by FROM nodes WHERE id = $1`, chosen.ID).Scan(&claimed), "read the claim")
			testutil.MustNoErr(t, f.db.QueryRow(`SELECT count(*) FROM reservations WHERE order_id = $1`, order.ID).Scan(&held), "count rows")
			if claimed.Valid || held != 0 {
				t.Errorf("after the refusal %s is claimed by %v and the order holds %d row(s), want neither", chosen.Name, claimed, held)
			}
		})
	}
}
