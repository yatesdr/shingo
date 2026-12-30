package dispatch

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/orders"
)

// robot_coming.go: the CLEAR of a cart a robot is coming for.

// RobotComingError refuses the CLEAR of a cart a robot is coming for: the clear
// would zero the cart and the order would carry it on empty. Error is the
// sentence the operator reads.
type RobotComingError struct {
	Label  string
	Node   string
	To     string // where the robot takes the cart
	Staged bool   // the robot stands at Node, waiting to lift it
}

func (e *RobotComingError) Error() string {
	if e.Staged {
		return fmt.Sprintf("Not cleared: a robot is staged at %s to take %s to %s.", e.Node, e.Label, e.To)
	}
	return fmt.Sprintf("Not cleared: a robot is on its way to take %s to %s.", e.Label, e.To)
}

func robotComing(o *domain.Order, cart *bins.Bin) *RobotComingError {
	return &RobotComingError{Label: cart.Label, Node: cart.NodeName, To: cartGoesTo(o, cart.ID),
		Staged: stagedToLiftAt(o, cart.NodeName)}
}

// RefuseRobotComingTx locks cart's row and refuses the CLEAR of a cart a robot
// is coming for: its claimant is an order the fleet holds
// (protocol.IsVendorTracked) whose plan lifts it here (liftsHere). Every other
// cart clears: one its claimant set down here and does not lift again, one
// claimed before the fleet's yes, one only reserved, one an ended order left.
// Nothing claims the cart between this read and the clear, which is in the same
// transaction.
// PIN: TestBinClearDoor_Arms
// PIN: TestScenario_TwoRobotLine_ThroughItsHome_LoaderCardWhileStaged
func RefuseRobotComingTx(tx *sql.Tx, cart *bins.Bin) error {
	var claimant sql.NullInt64
	if err := tx.QueryRow(`SELECT claimed_by FROM bins WHERE id = $1 FOR NO KEY UPDATE`, cart.ID).Scan(&claimant); err != nil {
		return fmt.Errorf("read who claims bin %d: %w", cart.ID, err)
	}
	if !claimant.Valid {
		return nil
	}
	o, err := orders.Get(tx, claimant.Int64)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read order %d, which claims bin %d: %w", claimant.Int64, cart.ID, err)
	}
	if !o.Status.IsVendorTracked() || !liftsHere(o, cart.NodeName) {
		return nil
	}
	return robotComing(o, cart)
}

// liftsHere reports whether o's plan lifts a cart at node: a pickup step there.
// An order with no stored plan (a plain move or retrieve, whose source may name
// a group, or nothing, until the pick) lifts the one cart it holds and sets
// nothing down before its drop, which hands the claim back: it lifts it.
func liftsHere(o *domain.Order, node string) bool {
	steps, planned := domain.PlanSteps(o.StepsJSON)
	if !planned {
		return true
	}
	for _, s := range steps {
		if s.Action == protocol.ActionPickup && s.Node == node {
			return true
		}
	}
	return false
}

// cartGoesTo is where o sets the cart binID down last: the drop of its last
// lift among o's carts, else o's delivery node (carts that name no set-down for
// it). A complex order's delivery node is its plan's last stop, which is not
// this cart's when it carries more than one: a single-robot swap ends at the
// old cart's destination.
func cartGoesTo(o *domain.Order, binID int64) string {
	to, last := o.DeliveryNode, -1
	for _, c := range o.Carts {
		if c.BinID != binID || c.PickStep == nil || c.DropStep == nil || *c.PickStep < last {
			continue
		}
		if node := domain.StepNode(o, *c.DropStep); node != "" {
			to, last = node, *c.PickStep
		}
	}
	return to
}

// stagedToLiftAt reports whether o's robot stands staged at node to lift the
// cart there next: Core reads o staged, the wait it stands at (the first not
// yet released, Order.WaitIndex) is at node, and the step after that wait is
// a pickup at node.
func stagedToLiftAt(o *domain.Order, node string) bool {
	if o == nil || o.Status != protocol.StatusStaged {
		return false
	}
	steps := domain.OrderPlan(o)
	waits := 0
	for i, s := range steps {
		if s.Action != protocol.ActionWait {
			continue
		}
		if waits == o.WaitIndex {
			return s.Node == node && i+1 < len(steps) && steps[i+1].Action == protocol.ActionPickup &&
				steps[i+1].Node == node
		}
		waits++
	}
	return false
}
