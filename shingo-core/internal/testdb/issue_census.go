package testdb

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// issue_census.go — the census of the ways an order comes to exist, and what
// each one's order holds at the commit that issues it. One table, three
// readers: the static arm (dispatch's TestCensus_Issuers) holds the Sites below
// to every caller of the issue on go/ast; the docker arms (dispatch's and
// engine's TestIssueCensus_AtCommit) issue one order through each door, with no
// acquirer acting on it, and hold its row and reservations at commit to At and
// Take. The record is taken at commit, so a hold written after the transaction
// (the recovery's pin) or by a later scanner pass is not read as the issue's
// own: a deferred constraint trigger on orders (InstallIssueCensus) reads the
// row as the inserting transaction commits.

// IssueDoor is one way an order comes to exist.
type IssueDoor struct {
	Name string // what the door is, in the words someone would use out loud
	// Site is "file:Func" for the function that calls the issue, module-root
	// relative (the static arm's unit: a caller, not a file).
	Site string
	// Arm is the package whose docker test issues through this door.
	Arm string
	At  AtCommit
	// Take is what becomes of a stranger's pending hold on the door's cart.
	Take Take
	Why  string
}

// AtCommit is what an order holds at the commit that issues it.
type AtCommit struct {
	NamedBin bool // orders.named_bin_id is stamped
	Robot    bool // orders.robot_id is stamped
	BinRow   bool // a pending bin reservation of the order's own
	SlotRow  bool // a pending slot reservation of the order's own
	// CartRow: an order_bins row names the door's cart (the one its rows hold,
	// else named_bin_id). Every door that stamps a cart should write its row in
	// the same transaction; a door that names none has none.
	CartRow bool
}

// Take is what becomes of a stranger's pending hold on the cart an order is
// issued for, at the issue's commit.
type Take string

const (
	// TakeNoCart: the door names no cart, so it meets no stranger at its issue.
	TakeNoCart Take = "no cart"
	// TakeTaken: the stranger's hold is gone at commit.
	TakeTaken Take = "taken"
	// TakeRefused: nothing is issued.
	TakeRefused Take = "refused"
	// TakeLeft: the order is issued and the stranger still holds the cart.
	TakeLeft Take = "left"
)

// IssueDoors is the census. Its order is the order the static arm reports in.
var IssueDoors = []IssueDoor{
	{Name: "wire plain order", Site: "dispatch/lifecycle_service.go:LifecycleService.issue", Arm: "dispatch",
		At: AtCommit{}, Take: TakeNoCart,
		Why: "an Edge station sends a retrieve: its row is not whole at its INSERT (the apply writes after it) and its pick rides as orders.plan, held after the gate and the slot by the acquire"},
	{Name: "wire named move", Site: "dispatch/lifecycle_service.go:LifecycleService.issue", Arm: "dispatch",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true, SlotRow: true}, Take: TakeTaken,
		Why: "an Edge station's move naming its bin (SEND BACK, W6's clear, a spare's return, a containment move): issued for its cart and holding it from its issue, parked or not, and holding its drop when the decision settled it on a position one carrier's at a time (the census drives a storage drop; a plain drop holds no slot); a station's move is a person's act and takes a stranger's pending hold out loud"},
	{Name: "complex intake", Site: "dispatch/complex_intake.go:Dispatcher.handleComplexOrderRequest", Arm: "dispatch",
		At: AtCommit{}, Take: TakeNoCart,
		Why: "an Edge station sends a multi-leg order: issued through the one issue, the row only (its steps and its coordinated part); it knows neither its carts nor its slots at plan grain, so its holds are the reserve pass's, every pass: the family's declared shape"},
	{Name: "dig legs", Site: "dispatch/compound.go:Dispatcher.issueLegsTx", Arm: "dispatch",
		At: AtCommit{CartRow: true, SlotRow: true}, Take: TakeTaken,
		Why: "a reshuffle's children in their parent's transaction: the blocker stamped and held by the parent's lane (no bin row), a stranger's pending hold on it stolen by rank, the parking pencilled"},
	{Name: "loader drain", Site: "dispatch/loader_window.go:Dispatcher.windowMove", Arm: "dispatch",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true, SlotRow: true}, Take: TakeRefused,
		Why: "an unloader with a drain box ticked moves a cart of that state into a free window (the window move): the cart and the window held from the issue; its read of carts passes over a held one (BinUnheldSQL), and Core's own errand takes nothing in the race after that read"},
	{Name: "the surplus arm", Site: "dispatch/loader_window.go:Dispatcher.windowMove", Arm: "dispatch",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true, SlotRow: true}, Take: TakeRefused,
		Why: "a kanban's keeper moves a resident above its want to a window of its unloader or a slot of its source (the window move): no_demand, projecting its material notices to the window's Edge and to nobody from a source's slot, its plan asking the drop's capacity; the cart and the place held from the issue; its list passes over a held cart (emptyCarrierWhere), and Core's own errand takes nothing in the race after that read"},
	{Name: "loader replenish", Site: "dispatch/lifecycle_service.go:LifecycleService.issue", Arm: "dispatch",
		At: AtCommit{SlotRow: true}, Take: TakeNoCart,
		Why: "a loader's windows are below level: Core asks for an empty or a full at the window it chose, holding the window from its issue (a window another order holds refuses the ask, and the loop asks at its next window)"},
	{Name: "person's bin move", Site: "engine/bin_move.go:Engine.CreateBinMove", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true}, Take: TakeTaken,
		Why: "a person moves one bin from Core's pages: the cart held from the issue, a stranger's pending hold taken out loud"},
	{Name: "stage 2's pull", Site: "dispatch/loader_window.go:Dispatcher.windowMove", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true, SlotRow: true}, Take: TakeRefused,
		Why: "a two-stage loader's stage 2 pulls a bare cart into a free window (the window move): the cart and the window held from the issue; its read of carts passes over a held one (BinUnheldSQL), and Core's own errand takes nothing in the race after that read (TestStage2Pull_NeverTakesAStrangersHold)"},
	{Name: "carried-bin recovery", Site: "engine/carried_bin_recovery.go:Engine.issueAndDispatchRecovery", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, Robot: true, BinRow: true, SlotRow: true}, Take: TakeTaken,
		Why: "an operator presses Recover: whole at its INSERT, the cart held and the robot pinned, and the drop its policy chose held when it is one carrier's at a time (dispatch.OneCarrierAt; the census drives a storage slot); a person pressed it, so a stranger's pending hold is taken out loud; dispatched in the door's own call through the held-bin body, and a fleet refusal ends it (owner, 2026-10-24: engineers handle it, it is usually for a good reason)"},
	{Name: "the cancel's return", Site: "engine/carried_bin_recovery.go:Engine.issueAndDispatchRecovery", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, Robot: true, BinRow: true, SlotRow: true}, Take: TakeRefused,
		Why: "an order cancelled while its robot carries a bin: Core asks that robot to set it down, through the recovery's door, nobody pressing anything; a stranger on the cart is the bin's last order, and the return stands down before it issues; whole at its INSERT, its exclusive drop held as the recovery's is, and dispatched as the recovery is, a fleet refusal ending it"},
	{Name: "the set-down bin's return", Site: "engine/set_down_return.go:Engine.issueSetDownReturn", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true}, Take: TakeRefused,
		Why: "a cancelled or failed order set a bin down short of its last drop: Core orders it home, nobody pressing anything, for a robot the fleet picks; no_demand, projecting its notices to the station its drop belongs to (recoveryStation), the drop chosen with room by the one chooser and held when it is one carrier's at a time (the census drives a plain node); a stranger on the cart is taking the bin already, and the return stands down before it issues"},
	{Name: "home clear", Site: "dispatch/clear_home.go:Dispatcher.IssueClearTx", Arm: "engine",
		At: AtCommit{}, Take: TakeNoCart,
		Why: "an Edge station clears a dedicated loader's home: the clear's parent row, delivering to the home"},
	{Name: "home clear's child", Site: "dispatch/clear_home.go:Dispatcher.IssueClearTx", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true}, Take: TakeRefused,
		Why: "the partial's move home, a leg of the clear in the parent's transaction, holding its cart from the issue as the station's act (a stranger met after the read is taken); the clear's read of buffer partials passes over a held one, so a stranger before it refuses the tap"},
	{Name: "home clear's spot move", Site: "dispatch/clear_home.go:Dispatcher.issueClearSpot", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true}, Take: TakeTaken,
		Why: "the clear's empty, moved at confirm to the buffer spot chosen then, a leg of the clear holding its cart from the issue; the clear is the station's act, so a stranger's pending hold on the empty is taken out loud, and a robot's refuses it"},
	{Name: "home clear's trade", Site: "dispatch/clear_home.go:Dispatcher.issueClearTrade", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true}, Take: TakeTaken,
		Why: "the clear's trade at confirm: the empty's move into the partial's place, sibling-linked to the partial's, holding its cart; the same take as the spot move"},
	{Name: "a LOAD's trip out", Site: "dispatch/send_out.go:Dispatcher.TapWindow", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true, SlotRow: true}, Take: TakeRefused,
		Why: "a person loads a bin at a loader's window: its trip out is issued in the LOAD's transaction for the bin and its part, holding the bin and, when its drop is one carrier's at a time and free (the census drives a storage slot), the drop; a bin another order holds refuses the LOAD, whose own trip a second LOAD replaces"},
	{Name: "a CLEAR's trip out", Site: "dispatch/send_out.go:Dispatcher.TapWindow", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true, SlotRow: true}, Take: TakeTaken,
		Why: "a person clears a bin at an unloader's window: the empty's trip out is issued in the CLEAR's transaction, holding what a LOAD's does; the CLEAR is a person's act, so a stranger's pending hold on the bin is taken out loud"},
	{Name: "a PUSH's trip out", Site: "dispatch/send_out.go:Dispatcher.TapWindow", Arm: "engine",
		At: AtCommit{CartRow: true, NamedBin: true, BinRow: true, SlotRow: true}, Take: TakeTaken,
		Why: "a person pushes a bin that stands at a loader's window with no trip: issued in the PUSH's transaction, holding what a CLEAR's does and taking as it does; a bin that has its trip is issued none"},
	{Name: "kanban level keeper", Site: "dispatch/lifecycle_service.go:LifecycleService.issue", Arm: "engine",
		At: AtCommit{SlotRow: true}, Take: TakeNoCart,
		Why: "a kanban is below its level: Core asks for an empty at the slot it pre-resolved, holding the slot from its issue"},
}

// InstallIssueCensus installs the at-commit record in db: a table and a
// deferred constraint trigger on orders that, as each inserting transaction
// commits, writes what the inserted row holds. Only for a database of the
// test's own (Open), never a shared one: it alters the schema.
func InstallIssueCensus(t testing.TB, db *store.DB) {
	t.Helper()
	if _, err := db.Exec(issueCensusDDL); err != nil {
		t.Fatalf("install the issue census: %v", err)
	}
}

// The cart is the one the order's rows hold, else its named_bin_id. A stranger
// is any other order holding a pending bin reservation on it.
var issueCensusDDL = `
CREATE TABLE issue_census_at_commit (
	order_id      bigint PRIMARY KEY,
	named_bin_id  bigint,
	robot_id      text NOT NULL,
	own_bin_rows  int NOT NULL,
	own_slot_rows int NOT NULL,
	stranger_rows int NOT NULL,
	cart_rows     int NOT NULL
);
CREATE FUNCTION issue_census_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	INSERT INTO issue_census_at_commit
	SELECT o.id, o.named_bin_id, o.robot_id,
	       (SELECT count(*) FROM reservations r
	         WHERE r.order_id = o.id AND r.resource_kind = 'bin' AND ` + reservations.BlockingStateSQL("r.") + `),
	       (SELECT count(*) FROM reservations r
	         WHERE r.order_id = o.id AND r.resource_kind = 'slot' AND ` + reservations.BlockingStateSQL("r.") + `),
	       (SELECT count(*) FROM reservations r
	         WHERE r.resource_kind = 'bin' AND ` + reservations.BlockingStateSQL("r.") + ` AND r.order_id <> o.id
	           AND r.bin_id = c.cart),
	       (SELECT count(*) FROM order_bins ob WHERE ob.order_id = o.id AND ob.bin_id = c.cart)
	  FROM orders o
	  -- The door's cart: the one its rows hold, else the one it names.
	  CROSS JOIN LATERAL (SELECT COALESCE(
	        (SELECT ob.bin_id FROM order_bins ob WHERE ob.order_id = o.id
	          ORDER BY ob.pick_step NULLS FIRST, ob.id LIMIT 1), o.named_bin_id) AS cart) c
	 WHERE o.id = NEW.id;
	RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER issue_census_at_commit AFTER INSERT ON orders
	DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION issue_census_at_commit();
`

// IssuedAtCommit is what order held at the commit that issued it, and what
// became of a stranger's pending hold on its cart (TakeTaken or TakeLeft; the
// caller knows whether the door names a cart). ok is false when no row of
// that id was ever committed.
func IssuedAtCommit(t testing.TB, db *store.DB, orderID int64) (at AtCommit, take Take, ok bool) {
	t.Helper()
	var named sql.NullInt64
	var robot string
	var ownBin, ownSlot, strangers, cartRows int
	err := db.QueryRow(`SELECT named_bin_id, robot_id, own_bin_rows, own_slot_rows, stranger_rows, cart_rows
		FROM issue_census_at_commit WHERE order_id = $1`, orderID).
		Scan(&named, &robot, &ownBin, &ownSlot, &strangers, &cartRows)
	if errors.Is(err, sql.ErrNoRows) {
		return AtCommit{}, TakeRefused, false
	}
	if err != nil {
		t.Fatalf("read the issue census for order %d: %v", orderID, err)
	}
	at = AtCommit{NamedBin: named.Valid, Robot: robot != "",
		BinRow: ownBin > 0, SlotRow: ownSlot > 0, CartRow: cartRows > 0}
	take = TakeTaken
	if strangers > 0 {
		take = TakeLeft
	}
	return at, take, true
}

// IssueCensusDB is a database of the test's own with the at-commit record
// installed.
func IssueCensusDB(t testing.TB) *store.DB {
	t.Helper()
	db := Open(t)
	InstallIssueCensus(t, db)
	return db
}

// StrangerHolds gives cart a stranger's pending hold: a queued retrieve that
// points at it and has promised it to itself.
func StrangerHolds(t testing.TB, db *store.DB, cart int64) {
	t.Helper()
	o := &orders.Order{EdgeUUID: fmt.Sprintf("stranger-%d", orderSeq.Add(1)), StationUID: "test",
		OrderType: "retrieve", Status: "queued", Quantity: 1}
	o.HoldFromBirth(cart)
	if err := db.CreateOrder(o); err != nil {
		t.Fatalf("the stranger: %v", err)
	}
	if err := reservations.Acquire(db, o.ID, o.ID, cart, "test"); err != nil {
		t.Fatalf("the stranger's hold on bin %d: %v", cart, err)
	}
}

// IssueDriver issues one order through a census door, on a database of its own
// with the at-commit record installed before anything is issued
// (IssueCensusDB), and returns that database and the id of the order the
// census row describes (0 when nothing was issued). stranger asks it to give
// the door's cart a stranger's pending hold first (StrangerHolds).
type IssueDriver func(t *testing.T, stranger bool) (*store.DB, int64)

// RunIssueCensus is a docker arm's body: every census row of arm has a driver,
// every driver drives a row, and what each row's order held at commit, and what
// became of a stranger's hold on its cart, are the row's.
func RunIssueCensus(t *testing.T, arm string, drivers map[string]IssueDriver) {
	t.Helper()
	named := map[string]bool{}
	for _, door := range IssueDoors {
		if door.Arm != arm {
			continue
		}
		named[door.Name] = true
		drive, ok := drivers[door.Name]
		if !ok {
			t.Errorf("census door %q has no driver in the %s arm", door.Name, arm)
			continue
		}
		t.Run(door.Name, func(t *testing.T) {
			t.Parallel()
			db, id := drive(t, false)
			at, _, ok := IssuedAtCommit(t, db, id)
			if !ok {
				t.Fatalf("%s issued nothing (order %d)", door.Name, id)
			}
			if at != door.At {
				t.Errorf("%s: at commit the order held %s, the census says %s (%s)",
					door.Name, at, door.At, door.Why)
			}
			if door.Take == TakeNoCart {
				return
			}
			db, id = drive(t, true)
			if _, take, _ := IssuedAtCommit(t, db, id); take != door.Take {
				t.Errorf("%s: a stranger's pending hold on its cart was %s, the census says %s", door.Name, take, door.Take)
			}
		})
	}
	for name := range drivers {
		if !named[name] {
			t.Errorf("driver %q drives no census door of the %s arm", name, arm)
		}
	}
}

func (a AtCommit) String() string {
	return fmt.Sprintf("{named_bin_id %v, robot_id %v, bin row %v, slot row %v, cart row %v}",
		a.NamedBin, a.Robot, a.BinRow, a.SlotRow, a.CartRow)
}
