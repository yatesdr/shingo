package dispatch

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// builder.go is the one issue. An order comes to exist one way: through the
// single INSERT (orders.Create), holding softly what its door already knows and
// will not re-choose, in the issue's transaction or not at all. IssueOrder
// issues in a transaction of its own; issue on the caller's (a compound's legs,
// a home clear's parent and first leg). The issue decides nothing a plan
// decides. TestCensus_Issuers names every caller of the INSERT, and
// testdb.IssueDoors says what each door's order holds at its commit.

// Need is what a door declares about the order it issues: the facts the row
// records that no plan decides, and what the order holds from its issue. The
// door fills it; the issue writes it verbatim. A door difference lives here,
// never as a parameter on the issue.
type Need struct {
	Type protocol.OrderType
	// Station is the uid of the station that asked; RequestedBy is the Core actor
	// that asked when no station did (domain.SplitRequester). At most one is set;
	// neither for Core's own errand.
	Station     string
	RequestedBy string
	Ref         string // the order's reference number (edge_uuid)
	Quantity    int64
	Priority    int
	Desc        string
	PayloadCode string
	OriginID    string
	OriginClass string
	// ProcessNode is the press the order serves (orders.process_node;
	// protocol.OrderRequest.ProcessNode), as its station named it, for every
	// kind of order: "" for an order for no press.
	ProcessNode string
	// Projects names the station the order projects to, and what it projects
	// there is its material notices alone: order.delivered and bin_picked_up,
	// which bind the bin at a node that station's Edge models. A stage-2 pull
	// names its window's Edge; a person's move names nobody (""), and then no
	// station hears anything of it. The door says it; the notifier only reads it.
	Projects string

	// StationKnows: the station the order names has its own row for it, because
	// it sent the order (the wire door) or the door projects it there (a Core
	// ask). A door whose station has no row writes a station-unaware row: no ack,
	// no waybill, no bookkeeping notice.
	StationKnows bool
	// Source and Delivery are the nodes as asked. The row's delivery is the
	// plan's Dest when the planner chose one, else what was asked; its source is
	// what was asked, or the cart's node when nothing was.
	Source   string
	Delivery string
	// SkipAutoConfirm is carried verbatim, as the sender stated it.
	SkipAutoConfirm bool
	// Hold is the quality hold the order's bin is put on or taken off, in the
	// issue's transaction (protocol.OrderRequest.QualityHoldBy, QualityRelease): a
	// station's order into containment or out of it. A plain move's bin is Cart; a
	// multi-leg order's is the one its pickup names, which it holds only from its
	// reserve pass. nil for every other order.
	Hold *store.HoldMark
	// SourceIntent is the sourcing intent when the type does not decide it: a
	// carried-bin recovery's on_deck. Blank takes the type's (SourceIntentForType).
	SourceIntent string
	// Recovers is the order whose bin a Core-minted return takes home
	// (orders.recovers_order_id): a cancelled or failed one, from the robot's
	// deck or from where it set the bin down short of its last drop, or, on the
	// bins page's Return, the bin's last order once that order is over; nil for
	// every other order. Written once, at its issue.
	Recovers *int64
	// Robot is the one robot the order is for, in the INSERT (orders.robot_id):
	// a carried-bin recovery's pin, the robot whose deck the bin rides. "" for
	// every other order, whose robot the fleet assigns at dispatch.
	Robot string
	// Steps is a multi-leg order's steps as resolved at its intake
	// (orders.steps_json); "" for every other order.
	Steps string
	// Complex is what a coordinated order states beyond the plain row; nil for
	// every simple order, and its presence is what makes the row coordinated.
	Complex *ComplexSpec
	// Sibling is the order this one is paired with (orders.sibling_order_uuid),
	// written with the row so the pointer can never be lost by a failed link
	// step after it: a two-robot swap's evac naming its supply, a home clear's
	// trade leg naming the partial's move. "" for every other order.
	Sibling string
	// Leg is a compound's child: its parent, its turn, and for a dig's leg the
	// bin it moves. nil for every root order.
	Leg *Leg
	// Want is the height the empty is wanted at, as a station stated it on its
	// request (protocol.OrderRequest.Want, orders.want): every find of the order
	// reads it. None for every other order.
	Want domain.Height

	// WHAT THE ORDER HOLDS FROM ITS ISSUE, softly, in the issue's transaction,
	// or the issue is refused.
	//
	// Cart is the one carrier the order is for: its pending bin row is taken in
	// the issue's transaction, its order_bins row is written with the INSERT
	// (HoldFromBirth), and named_bin_id is stamped on the order ("an order for
	// one carrier"). 0: the acquire finds one, and the planner's pick rides the
	// row as orders.plan.
	Cart int64
	// Window is the drop when it is one carrier's at a time (a loader window,
	// a storage slot): it is the order's delivery, so a need names it or
	// Delivery, never both. It is held as a pending slot row in the issue's
	// transaction, before the cart, so a later ask chooses another window
	// (plan.LoaderWindows) and the acquire reuses the row (holdPosition). A
	// window another order holds refuses the issue (ErrWindowTaken), unless a
	// person asked and the holder's row is pending: then it is taken out loud
	// (holdWindow). A dig that outranks the order may take it
	// (store.TakeSlotByRank).
	Window *nodes.Node
	// WaitsForWindow issues the order without its window where another order
	// holds it, and takes the window from nobody: a tap's order, whose cart waits
	// where it stands. The scanner takes the window for it when it can, as it does
	// for any waiting move, and writes the wait until then.
	WaitsForWindow bool
	// By is who asked: Person(name) for a person (a station or a page), the zero
	// value for Core's own errand. It decides whether a stranger's soft hold on
	// the cart is taken.
	By Actor
}

// Leg is a compound's child as its issue writes it: its parent
// (orders.parent_order_id), its turn among the parent's legs (sequence), and,
// for a dig's leg, the bin it moves. A dig leg's bin is its order_bins row,
// written with the INSERT (HoldFromBirth), and is held by its parent's lane
// with no reservation row: one bin may be two legs' (an unbury followed by a
// retrieve of the same bin) and the bin index admits one active row. Its claim is its hand's. A leg that holds its bin by a row (the
// home clear's) declares it as the need's Cart, and Bin is 0.
type Leg struct {
	Parent   int64
	Sequence int
	Bin      int64
}

// ComplexSpec is the part of a coordinated order's row only complex intake
// states: the claim's SEER routing hints, kept because dispatch happens later
// (domain.Order.KeyRoute). The press it serves is every order's
// (Need.ProcessNode). There is no coordinated flag: a need with a ComplexSpec
// is coordinated. Its swap sibling is the need's (Need.Sibling), as a home
// clear's trade leg's is.
type ComplexSpec struct {
	KeyRoute []string
	KeyTask  string
}

// Actor is who asked for an order. A person is authoritative over another
// order's soft hold, never over a robot; Core's own errand takes nothing. The
// zero value is Core's errand.
type Actor struct{ person string }

// Person is an order a person asked for: a station's or a page's actor.
func Person(name string) Actor { return Actor{person: name} }

// Taken is what a person's issue took from strangers (store.TakeSoftHolds):
// the orders for that one cart whose soft hold it took, which the caller ends
// by name once the issue has committed, and how many other holders it
// un-pointed, which re-find on their next pass; and the order whose pending
// hold on the declared window it took (holdWindow), 0 for none, which is told
// slot-taken.
type Taken struct {
	Named     []int64
	Unpointed int
	Window    int64
	// windowTell is the window holder's tell, queued on the issue's
	// transaction by its owner (issueOwnTx) before it commits.
	windowTell store.HolderTell
}

// row is the order a need and a plan describe, born `pending`. It writes
// nothing.
func row(need Need, p plan.Plan) *orders.Order {
	o := &orders.Order{
		EdgeUUID:             need.Ref,
		StationUID:           need.Station,
		RequestedBy:          need.RequestedBy,
		OrderType:            need.Type,
		Status:               protocol.StatusPending,
		Quantity:             need.Quantity,
		SourceNode:           need.Source,
		DeliveryNode:         need.Delivery,
		Priority:             need.Priority,
		PayloadDesc:          need.Desc,
		PayloadCode:          need.PayloadCode,
		SkipAutoConfirm:      need.SkipAutoConfirm,
		OriginID:             need.OriginID,
		OriginClass:          need.OriginClass,
		ProcessNode:          need.ProcessNode,
		SourceIntent:         need.SourceIntent,
		StationUnaware:       !need.StationKnows,
		ProjectsToStationUID: need.Projects,
		RecoversOrderID:      need.Recovers,
		StepsJSON:            need.Steps,
		SiblingOrderUUID:     need.Sibling,
		RobotID:              need.Robot,
		Want:                 need.Want,
	}
	if o.SourceIntent == "" {
		o.SourceIntent = SourceIntentForType(need.Type)
	}
	if c := need.Complex; c != nil {
		o.Coordinated = true
		o.KeyRoute, o.KeyTask = c.KeyRoute, c.KeyTask
	}
	// held is the cart the order is born holding (a dig leg's bin, a named
	// cart), 0 for none.
	var held int64
	if l := need.Leg; l != nil {
		parent := l.Parent
		o.ParentOrderID, o.Sequence = &parent, l.Sequence
		held = l.Bin
	}
	if p.Dest != nil {
		o.DeliveryNode = p.Dest.Name
	}
	if need.Window != nil {
		o.DeliveryNode = need.Window.Name
	}
	switch {
	case need.Cart != 0:
		// The cart is the order's from its issue, so the node it stands on is
		// the order's source. A pick that is not held never names the source:
		// the asked source (blank, a node or a group) scopes any re-pick.
		cart := need.Cart
		held, o.NamedBinID = cart, &cart
		if o.SourceNode == "" {
			o.SourceNode = p.Node.Name
		}
	case p.Outcome == plan.OutcomeFound && p.Bin != nil && p.Node != nil:
		o.Plan = &domain.PlannedPick{BinID: p.Bin.ID, Node: p.Node.Name, Payload: p.Bin.PayloadCode,
			Status: string(p.Bin.Status), Confirmed: p.Bin.ManifestConfirmed}
	}
	// The cart it is born holding, as its rows: Create writes them with it.
	if held != 0 {
		o.HoldFromBirth(held)
	}
	return o
}

// issue writes the order a door's need and the planner's plan describe, on the
// caller's transaction, holding what the need declares: the row (orders.Create,
// with its creation history), its window, the order's soft hold on its cart
// (holdCart), then the quality hold a station asked for or ended (Hold): last,
// so the order rows of the cart's other holders are locked before its bin row,
// as an order's end locks the two (store.TerminalizeOrderTx). A hold that cannot
// be taken refuses the issue and rolls the transaction back. The wire door's
// plan may have found nothing: the row is issued either way.
// PIN: TestLockOrderPin_ASecondReleaseAndTheFirstsEndDoNotDeadlock
func issue(tx *sql.Tx, need Need, p plan.Plan) (*orders.Order, Taken, error) {
	if p.Refused != nil {
		return nil, Taken{}, errors.New("issue: the plan is not satisfiable")
	}
	if need.Cart != 0 && need.Source == "" && p.Node == nil {
		return nil, Taken{}, errors.New("issue: an order for a bin names its source or the node the bin stands on")
	}
	if need.Hold != nil && need.Hold.Bin == 0 {
		return nil, Taken{}, errors.New("issue: a hold marker needs the bin it marks")
	}
	if need.Leg != nil && need.Leg.Bin != 0 && need.Cart != 0 {
		return nil, Taken{}, errors.New("issue: a leg holds its bin by its parent's lane or by naming it, never both")
	}
	if need.Window != nil && need.Delivery != "" {
		return nil, Taken{}, errors.New("issue: a declared window is the delivery; a need names one or the other")
	}
	o := row(need, p)
	// An order born holding a cart (a named cart, a dig leg's bin) writes the
	// cart's rows in its own INSERT (orders.Create).
	if err := orders.Create(tx, o); err != nil {
		return nil, Taken{}, err
	}
	// The window, before the cart: a window lost to another order since the
	// door read it free is no issue, and the door asks at its next window.
	var taken Taken
	if need.Window != nil {
		by := need.By
		if need.WaitsForWindow {
			by = Actor{}
		}
		var err error
		taken.Window, taken.windowTell, err = holdWindow(tx, o.ID, need.Window, by)
		if err != nil && !(need.WaitsForWindow && errors.Is(err, ErrWindowTaken)) {
			return nil, Taken{}, err
		}
	}
	if need.Cart != 0 {
		var err error
		if taken.Named, taken.Unpointed, err = holdCart(tx, o.ID, need); err != nil {
			return nil, Taken{}, err
		}
	}
	if need.Hold != nil {
		if err := store.MarkHoldTx(tx, *need.Hold); err != nil {
			return nil, Taken{}, fmt.Errorf("the quality hold of bin %d: %w", need.Hold.Bin, err)
		}
	}
	return o, taken, nil
}

// holdCart takes the issuing order's soft hold on its cart, in the issue's
// transaction, and returns whom it took the cart from (Taken.Named, Unpointed).
// A person takes a stranger's pending hold out loud, Core's errand takes
// nothing, nobody takes a confirmed hold.
func holdCart(tx *sql.Tx, orderID int64, need Need) (named []int64, unpointed int, err error) {
	// Asked first: an issue that meets no stranger reads nothing more. A root
	// order owns its own lane rows; a leg's are its parent's.
	owner := orderID
	if need.Leg != nil {
		owner = need.Leg.Parent
	}
	err = reservations.Acquire(tx, orderID, owner, need.Cart, "reserveForDispatch")
	if !errors.Is(err, reservations.ErrReservationConflict) || need.By.person == "" {
		// Held, or refused: another order holds the cart and Core's own errand
		// takes nothing.
		return nil, 0, err
	}
	// A PERSON ASKED, so a stranger's pending hold is taken out loud: the
	// holder is un-pointed and told, and one that is itself an order for this
	// cart is handed back to be ended by name (store.TakeSoftHolds). A
	// confirmed hold is a robot's and refuses the issue.
	note := store.HolderNote{
		Reason: FormatQueueSentence(protocol.QueueWaitingForMaterial, QueueParams{TakenByOrderID: orderID}),
		Code:   protocol.QueueWaitingForMaterial,
		Cause:  string(CauseBinTaken),
		Actor:  need.By.person,
	}
	if named, unpointed, err = store.TakeSoftHolds(tx, need.Cart, orderID, note); err != nil {
		return nil, 0, err
	}
	return named, unpointed, reservations.Acquire(tx, orderID, owner, need.Cart, "reserveForDispatch")
}

// holdWindow takes the issuing order's pending slot row on its declared window,
// in the issue's transaction, and returns the order it took the window from (0
// for none). A window another order holds refuses Core's own errand
// (ErrWindowTaken). A PERSON ASKED, so a stranger's pending hold on the window
// is taken out loud, one rule for the cart and the position (ground rule 3):
// the holder's row is deleted and it is told slot-taken, naming the taker, as a
// dig's ranked take tells it (store.TakeSlotForPersonTx). A robot's hold (a
// confirmed row, or a holder already handed to the fleet) refuses a person too,
// naming its holder.
func holdWindow(tx *sql.Tx, orderID int64, window *nodes.Node, by Actor) (int64, store.HolderTell, error) {
	err := reservations.AcquireSlot(tx, orderID, window.ID, "reserveSlot")
	if !errors.Is(err, reservations.ErrReservationConflict) {
		if err != nil {
			return 0, store.HolderTell{}, fmt.Errorf("hold window %s: %w", window.Name, err)
		}
		return 0, store.HolderTell{}, nil
	}
	if by.person == "" {
		return 0, store.HolderTell{}, fmt.Errorf("%w: %s", ErrWindowTaken, window.Name)
	}
	note := store.HolderNote{
		Reason: FormatQueueSentence(protocol.QueueWaitingForSlot, QueueParams{TakenByOrderID: orderID}),
		Code:   protocol.QueueWaitingForSlot,
		Cause:  string(CauseSlotTaken),
		Actor:  by.person,
	}
	holder, ht, err := store.TakeSlotForPersonTx(tx, window.ID, orderID, note)
	if !errors.Is(err, store.ErrNoSlotTake) {
		return holder, ht, err
	}
	robot, err := store.SlotHolderTx(tx, window.ID, orderID)
	if err != nil {
		return 0, store.HolderTell{}, err
	}
	return 0, store.HolderTell{}, fmt.Errorf("%w: %s (order %d's robot holds it)", ErrWindowTaken, window.Name, robot)
}

// IssueOrder issues an order in a transaction of its own: the row, its history
// and its holds, or none of them (issue).
func (d *Dispatcher) IssueOrder(need Need, p plan.Plan) (*orders.Order, Taken, error) {
	return issueOwnTx(d.db, need, p)
}

// issueOwnTx is IssueOrder's body, for admission, which issues without the
// Dispatcher (LifecycleService.issue).
func issueOwnTx(db *store.DB, need Need, p plan.Plan) (*orders.Order, Taken, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, Taken{}, err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	o, taken, err := issue(tx, need, p)
	if err != nil {
		return nil, Taken{}, err
	}
	// A window a person's order took from a stranger tells the stranger its new
	// wait, in this transaction.
	if err := db.QueueHolderTellTx(tx, taken.windowTell); err != nil {
		return nil, Taken{}, err
	}
	if err := tx.Commit(); err != nil {
		return nil, Taken{}, err
	}
	return o, taken, nil
}

// ErrWindowTaken is an issue refused because the window its need declares
// (Need.Window) is held by another order: nothing was written. The refusal
// names the window, and for a person's order the robot's order that holds it
// (holdWindow). Its readers outside the package are the level keeper's
// loop (engine KanbanKeeper.createAsks), which goes on to its next slot, and the
// carried-bin recovery, which refuses (CarriedBinNotRecoverable).
var ErrWindowTaken = errors.New("the window is held by another order")

// NotAtSourceError is a move refused at its issue because the bin it names is
// not on its source. Error is the sentence the station shows.
type NotAtSourceError struct {
	BinID  int64
	Label  string // "" when no bin has the id
	Source string
}

func (e *NotAtSourceError) Error() string {
	bin := e.Label
	if bin == "" {
		bin = fmt.Sprintf("%d", e.BinID)
	}
	return fmt.Sprintf("bin %s is not at that source (%s)", bin, e.Source)
}

// BinChangedError is a person's order refused at its birth because the bin it
// names is no longer what they saw when they pressed. Its text is the sentence
// the station shows.
type BinChangedError struct{ says string }

func (e *BinChangedError) Error() string { return e.says }

// CartHeldError is a person's order refused at its issue because a robot's
// order holds the bin it is for: a confirmed hold, which nobody takes. Error is
// the sentence the station shows. Holder is 0 when the holder was not read.
type CartHeldError struct {
	BinID  int64
	Label  string
	Holder int64
}

func (e *CartHeldError) Error() string {
	bin := e.Label
	if bin == "" {
		bin = fmt.Sprintf("%d", e.BinID)
	}
	if e.Holder == 0 {
		return fmt.Sprintf("bin %s is held by another order", bin)
	}
	return fmt.Sprintf("bin %s is held by order %d", bin, e.Holder)
}

// PlanKanbanSlot asks the planner for the slot one keeper ask fills
// (plan.KanbanSlot), through the tick's one view of the kanban
// (store.KanbanAskReads), so a burst of asks reads the group once.
func (d *Dispatcher) PlanKanbanSlot(reads plan.Reader, group *nodes.Node, binTypeID int64) (*binresolver.ResolveResult, error) {
	return d.pure.Over(reads).KanbanSlot(group, binTypeID)
}

// PlanGroupStoreSlot asks the planner for the slot a carrier is stored in when it
// goes into a group (plan.GroupStoreSlot).
func (d *Dispatcher) PlanGroupStoreSlot(group *nodes.Node, payloadCode string, stated binresolver.BinTypeStatement) (*binresolver.ResolveResult, error) {
	return d.pure.GroupStoreSlot(group, payloadCode, stated)
}

// PlanMove asks the planner for a bin move: it validates a named bin (Given),
// or chooses one at the source when none is named.
func (d *Dispatcher) PlanMove(g plan.Given) plan.Plan {
	if g.Bin != nil {
		return d.pure.ValidateMove(g)
	}
	return d.pure.ChooseMove(g.Source, g.Dest)
}

// CapacitySentence is the operator sentence for a blocked capacity verdict that
// refuses a person's ask, as the preview says it; nothing asks again for the person
// where the read failed.
func CapacitySentence(v plan.CapacityVerdict) string {
	if v.Cause.Unread() {
		return "Core's database did not answer. Try again."
	}
	return FormatQueueSentence(protocol.QueueWaitingForSlot, queueParamsOf(v.Params))
}
