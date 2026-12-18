package orders

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/domain"
	"shingocore/store/internal/helpers"
)

// plan_change.go — the plan-change door's write: the statement every plan
// writer in dispatch changes a live order's stored plan (orders.steps_json)
// through, with what follows it, in one transaction. Its one caller is
// store.DB.ChangePlan, called from dispatch.storePlanText alone; the few
// statements that write the column with a guard of their own are named by
// TestCensus_ThePlanIsWrittenThroughTheDoor.

// PlanChange is one write of a live order's stored plan.
type PlanChange struct {
	ID int64
	// WaitIndex and StepsWas are the wait the order stood at and its plan, as
	// the writer read them. The write is refused when either has moved or the
	// order has ended.
	WaitIndex int
	StepsWas  string
	StepsNow  string
	// DeliveryNode and SourceNode, when not nil, are written with the plan.
	DeliveryNode, SourceNode *string
	// Bins is what the order's bin rows do with the plan.
	Bins BinRows
}

// BinRows is a plan change's write to the order's bin rows (order_bins),
// whose steps are positions in the plan. The zero value writes nothing. At
// most one is set:
//
//	Shift       each row's pick and drop step move old → new
//	            (ShiftOrderBinSteps' rule): the plan's steps moved
//	OpenDropAt  every open lift picked before the step is set down at it: a
//	            drop appended to a plan whose lift had none yet
//	Rows        the rows become exactly these (ReplaceOrderBins' rule), set
//	            with Replace: steps were added or removed
type BinRows struct {
	Shift      map[int]int
	OpenDropAt *int
	Replace    bool
	Rows       []OrderBinRow
}

// ErrPlanChangeRefused is a plan change refused because the order is no
// longer at the wait, or no longer carries the plan, that its writer read, or
// it has ended. Nothing was written.
var ErrPlanChangeRefused = errors.New("the order's wait, plan or status changed since its plan was read")

// ChangePlanTx writes c on tx, compare-and-set on the wait, the plan and a
// live status (ClaimAppend's guard), or refuses with ErrPlanChangeRefused:
//
//  1. the row is locked while it still matches, and steps_done read;
//  2. the plan, the columns, updated_at, and the version, bumped when what the
//     station sees of a stored plan (domain.StationSteps) changes;
//  3. the bin rows (c.Bins).
//
// It returns the row as written (Told) and, when the version was bumped, the
// station's view of the new plan, for the tell the caller queues on tx.
// PIN: TestChangePlan_RefusedOnAMovedWaitAChangedPlanOrAnEndedOrder
// PIN: TestChangePlan_AFailureAfterThePlanLeavesNothing
func ChangePlanTx(tx *sql.Tx, c PlanChange) (Told, *protocol.OrderSteps, error) {
	guard := fmt.Sprintf(`id=$1 AND wait_index=$2 AND steps_json=$3 AND status NOT IN (%s)`,
		protocol.TerminalStatusSQLList())
	var done int
	err := tx.QueryRow(`SELECT steps_done FROM orders WHERE `+guard+` FOR UPDATE`,
		c.ID, c.WaitIndex, c.StepsWas).Scan(&done)
	if errors.Is(err, sql.ErrNoRows) {
		return Told{}, nil, fmt.Errorf("order %d: %w", c.ID, ErrPlanChangeRefused)
	}
	if err != nil {
		return Told{}, nil, fmt.Errorf("lock order %d for its plan: %w", c.ID, err)
	}
	// An order stored with no plan (its station sent no steps) is known to the
	// station by its columns: the first plan Core writes for it is not news.
	var view *protocol.OrderSteps
	now := domain.StationSteps(c.StepsNow, done)
	if c.StepsWas != "" && !domain.SameStationSteps(domain.StationSteps(c.StepsWas, done), now) {
		view = &now
	}
	told, err := ScanTold(tx.QueryRow(`UPDATE orders SET steps_json=$4, updated_at=$5,
		delivery_node=COALESCE($6, delivery_node), source_node=COALESCE($7, source_node),
		version=version+CASE WHEN $8 THEN 1 ELSE 0 END
		WHERE `+guard+ToldReturning,
		c.ID, c.WaitIndex, c.StepsWas, c.StepsNow, clock.Now().UTC(),
		helpers.NullableString(c.DeliveryNode), helpers.NullableString(c.SourceNode), view != nil))
	if errors.Is(err, sql.ErrNoRows) {
		return Told{}, nil, fmt.Errorf("order %d: %w", c.ID, ErrPlanChangeRefused)
	}
	if err != nil {
		return Told{}, nil, fmt.Errorf("write order %d's plan: %w", c.ID, err)
	}
	if err := writeBinRowsTx(tx, c.ID, c.Bins); err != nil {
		return Told{}, nil, err
	}
	return told, view, nil
}

// writeBinRowsTx is a plan change's write to the order's bin rows.
func writeBinRowsTx(tx *sql.Tx, orderID int64, b BinRows) error {
	switch {
	case b.Replace:
		return ReplaceOrderBins(tx, orderID, b.Rows)
	case b.OpenDropAt != nil:
		if _, err := tx.Exec(`UPDATE order_bins SET drop_step = $2
			WHERE order_id = $1 AND drop_step IS NULL AND pick_step IS NOT NULL AND pick_step < $2`,
			orderID, *b.OpenDropAt); err != nil {
			return fmt.Errorf("set the open lift's drop of order %d to step %d: %w", orderID, *b.OpenDropAt, err)
		}
	case len(b.Shift) > 0:
		return shiftOrderBinStepsTx(tx, orderID, b.Shift)
	}
	return nil
}
