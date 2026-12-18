package orders

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"

	"shingo/protocol"
	"shingoedge/store"
	"shingoedge/store/orders"
)

// ErrInvalidTransition is the sentinel behind Transition's refusal, so a caller
// mirroring Core's state can tell "this order cannot go there" from any other
// failure without matching on error text.
var ErrInvalidTransition = errors.New("invalid transition")

type LifecycleService struct {
	db      *store.DB
	emitter EventEmitter
	debug   DebugLogFunc

	// deliveredSeeds carries order.delivered's facts into applyTransition's
	// emit, keyed by order id: HandleDelivered stores them just before the
	// delivered transition, on the same goroutine, and applyTransition takes
	// them. Another path to delivered (a forced reconcile snapshot) finds none,
	// and its event says no notice is behind it.
	deliveredSeeds sync.Map
}

// deliveredSeed is what an order.delivered leaves for the delivered emit.
// binDestNode is the Core dot-name of the node the carried bin landed at
// (protocol.OrderDelivered.BinDestNode). fromNotice says the notice itself is
// behind the event (EventEmitter.EmitOrderDelivered).
type deliveredSeed struct {
	binDestNode string
	fromNotice  bool
}

func newLifecycleService(db *store.DB, emitter EventEmitter, debug DebugLogFunc) *LifecycleService {
	return &LifecycleService{db: db, emitter: emitter, debug: debug}
}

func (s *LifecycleService) Transition(orderID int64, newStatus protocol.Status, detail string) error {
	order, err := s.db.GetOrder(orderID)
	if err != nil {
		return fmt.Errorf("get order: %w", err)
	}
	if !IsValidTransition(order.Status, newStatus) {
		if order.Status == newStatus || IsTerminal(order.Status) {
			return nil // idempotent: already in target state or terminal
		}
		return fmt.Errorf("%w from %s to %s", ErrInvalidTransition, order.Status, newStatus)
	}
	return s.applyTransition(order, newStatus, detail, false)
}

func (s *LifecycleService) ForceTransition(orderID int64, newStatus protocol.Status, detail string) error {
	order, err := s.db.GetOrder(orderID)
	if err != nil {
		return err
	}
	if order.Status == newStatus {
		return nil
	}
	return s.applyTransition(order, newStatus, detail, true)
}

// ApplyCoreStatus maps a status a version-0 Core pushes onto the Edge's row,
// on the live path (Manager.HandleCoreStatusPush); a versioned word goes
// through the applier instead (CoreWord). A row that has ended is never moved,
// the guard it shares with ApplyCoreStatusSnapshot. Arms:
//
//   - dispatched, in_transit, faulted, queued: forced, not validated. The
//     Edge mirrors Core's word and does not gate it, so a push that skips an
//     intermediate (Core coalesced a burst) or moves backward (a re-queue)
//     still lands, and the dedicated envelopes after it stay legal.
//   - confirmed: forced, for a confirm Core made alone (the stuck-delivered
//     sweep, a compound child's auto-confirm, a force-confirm), with no
//     receipt sent back.
//   - anything else writes nothing: staged, delivered, failed, cancelled and
//     skipped are their dedicated envelopes' (with the bin, the reason), and no
//     Core at or above protocol.FloorCore sends sourcing.
//
// PIN: TestApplyCoreStatus_ForcesFleetStatusOverSkippedIntermediate, TestApplyCoreStatus_BackwardPushMirrorsCore, TestApplyCoreStatus_AdoptsCoreConfirm, TestApplyCoreStatus_TerminalNotResurrected
func (s *LifecycleService) ApplyCoreStatus(order *orders.Order, coreStatus protocol.Status, detail string) error {
	switch coreStatus {
	case StatusDispatched, StatusInTransit, StatusFaulted, StatusQueued:
		if IsTerminal(order.Status) {
			// Core's terminal envelopes own the terminal edge.
			return nil
		}
		// Forced: a mirror does not validate its source, as the boot
		// snapshot does not.
		return s.ForceTransition(order.ID, coreStatus, detail)
	case StatusConfirmed:
		// A status write only, not Manager.ConfirmDelivery, whose receipt
		// would answer Core's confirm with a receipt. applyTransition still
		// fires the completion, which the engine handles locally.
		if IsTerminal(order.Status) {
			return nil
		}
		return s.ForceTransition(order.ID, coreStatus, detail)
	default:
		return nil
	}
}

func (s *LifecycleService) applyTransition(order *orders.Order, newStatus protocol.Status, detail string, forced bool) error {
	oldStatus := order.Status
	if forced {
		s.debug.Log("force transition: id=%d uuid=%s %s->%s", order.ID, order.UUID, oldStatus, newStatus)
	} else {
		s.debug.Log("transition: id=%d uuid=%s %s->%s", order.ID, order.UUID, oldStatus, newStatus)
	}
	if err := s.db.UpdateOrderStatus(order.ID, string(newStatus)); err != nil {
		return fmt.Errorf("update order status: %w", err)
	}
	// A leg that ends takes its release intent with it, before the emit.
	if IsTerminal(newStatus) && order.ReleaseIntent != "" {
		if err := s.db.SetOrderReleaseIntent(order.ID, ""); err != nil {
			log.Printf("clear release intent for order %d: %v", order.ID, err)
		}
	}
	if err := s.db.InsertOrderHistory(order.ID, string(oldStatus), string(newStatus), detail); err != nil {
		log.Printf("insert order history: %v", err)
	}
	updated, _ := s.db.GetOrder(order.ID)
	eta := ""
	if updated != nil && updated.ETA != nil {
		eta = *updated.ETA
	}
	s.emitter.EmitOrderStatusChanged(order.ID, order.UUID, order.OrderType, string(oldStatus), string(newStatus), eta, nil, order.ProcessNodeID)
	// Delivered fires before the terminal branch, whenever the operator
	// confirms. BinID is read from the row as written: HandleDelivered may
	// have just stamped Core's bin id.
	if newStatus == StatusDelivered {
		var binID *int64
		if updated != nil {
			binID = updated.BinID
		}
		// The notice's facts, stashed by HandleDelivered; absent for a
		// forced delivery.
		var seed deliveredSeed
		if v, ok := s.deliveredSeeds.LoadAndDelete(order.ID); ok {
			seed = v.(deliveredSeed)
		}
		s.emitter.EmitOrderDelivered(order.ID, order.UUID, order.OrderType, order.ProcessNodeID, binID, seed.binDestNode, order.DeliveryNode, seed.fromNotice)
	}
	if IsTerminal(newStatus) {
		s.emitter.EmitOrderCompleted(order.ID, order.UUID, order.OrderType, nil, order.ProcessNodeID, "")
		if newStatus == StatusFailed {
			// No code: Core's code rides only its versioned tell (core_word.go).
			s.emitter.EmitOrderFailed(order.ID, order.UUID, order.OrderType, "", detail)
		}
	}
	return nil
}

func (s *LifecycleService) HandleDelivered(order *orders.Order, statusDetail string, binID *int64, seed deliveredSeed) error {
	// Core's bin id at delivery onto the row (nil for a multi-bin order); the
	// seed is stashed for applyTransition's delivered emit.
	s.writeDeliveredFacts(order, binID)
	s.deliveredSeeds.Store(order.ID, seed)
	defer s.deliveredSeeds.Delete(order.ID)
	return s.Transition(order.ID, StatusDelivered, statusDetail)
}

// writeDeliveredFacts writes what order.delivered says about the carrier onto
// the order: Core's bin id at delivery (nil for a multi-bin order writes
// nothing).
func (s *LifecycleService) writeDeliveredFacts(order *orders.Order, binID *int64) {
	if binID != nil {
		if err := s.db.UpdateOrderBinID(order.ID, binID); err != nil {
			log.Printf("update order bin_id: %v", err)
		}
	}
}

// encodeSnapshotFaultRef renders the fleet's reason as the JSON the Edge column
// stores, or "" when Core sent none.
func encodeSnapshotFaultRef(ref *protocol.TermRef) string {
	if ref == nil || ref.Empty() {
		return ""
	}
	b, err := json.Marshal(ref)
	if err != nil {
		return ""
	}
	return string(b)
}

func (s *LifecycleService) ApplyCoreStatusSnapshot(snapshot protocol.OrderStatusSnapshot) error {
	order, err := s.db.GetOrderByUUID(snapshot.OrderUUID)
	if err != nil {
		return err
	}
	// An ended row is left as it ended, the side writes below included: the
	// live path's guard, which a repair path should not weaken.
	// PIN: TestStatusMirrorPin_TheReconcileLeavesAConfirmedRowConfirmed
	if IsTerminal(order.Status) {
		return nil
	}
	// sourcing takes the default arm, as on the live path.
	snapStatus := protocol.Status(snapshot.Status)

	// The fault clock goes before the unchanged-status return: the case this
	// is for is a restart beside an order already faulted, whose row says
	// faulted too. It is derived from the status, as the live path's is
	// (messaging EdgeHandler.HandleOrderUpdate).
	if snapshot.Found {
		if snapStatus == protocol.StatusFaulted {
			if ferr := s.db.SetOrderFaultClock(order.UUID,
				snapshot.FaultSince, snapshot.FaultDeadline,
				snapshot.FaultNoticeAfterS, encodeSnapshotFaultRef(snapshot.FaultRef)); ferr != nil {
				log.Printf("lifecycle: snapshot set fault clock for %s: %v", order.UUID, ferr)
			}
		} else if order.FaultSince != nil {
			if ferr := s.db.SetOrderFaultClock(order.UUID, nil, nil, 0, ""); ferr != nil {
				log.Printf("lifecycle: snapshot clear fault clock for %s: %v", order.UUID, ferr)
			}
		}
	}

	if !snapshot.Found || snapStatus == "" || snapStatus == order.Status {
		return nil
	}

	// The queue reason and code land with the status, as on the live path; a
	// failed write is logged and the reconcile goes on.
	if snapshot.QueueReason != "" || order.QueueReason != "" {
		if qerr := s.db.SetOrderQueueReason(order.UUID, snapshot.QueueReason, snapshot.QueueCode); qerr != nil {
			log.Printf("lifecycle: snapshot set queue_reason for %s: %v", order.UUID, qerr)
		}
	}

	detail := "startup reconciliation with core"
	// An ending carries Core's reason; a non-ending keeps the note.
	// PIN: TestApplyCoreStatusSnapshot_AnEndingCarriesCoresReason
	if snapshot.ErrorDetail != "" && (snapStatus == StatusCancelled || snapStatus == StatusFailed || snapStatus == StatusSkipped) {
		detail = snapshot.ErrorDetail
	}
	switch snapStatus {
	case StatusConfirmed:
		if order.Status == StatusDelivered {
			return s.Transition(order.ID, StatusConfirmed, detail)
		}
		return s.ForceTransition(order.ID, StatusConfirmed, detail)
	case StatusCancelled:
		return s.ForceTransition(order.ID, StatusCancelled, detail)
	case StatusFailed:
		return s.ForceTransition(order.ID, StatusFailed, detail)
	case StatusSkipped:
		return s.ForceTransition(order.ID, StatusSkipped, detail)
	case StatusDelivered:
		return s.ForceTransition(order.ID, StatusDelivered, detail)
	case StatusStaged:
		return s.ForceTransition(order.ID, StatusStaged, detail)
	case StatusInTransit:
		return s.ForceTransition(order.ID, StatusInTransit, detail)
	case StatusAcknowledged:
		return s.ForceTransition(order.ID, StatusAcknowledged, detail)
	case StatusQueued:
		return s.ForceTransition(order.ID, StatusQueued, detail)
	case StatusDispatched, StatusFaulted:
		// The live path stores these too, so a restart while Core reports
		// one does not leave the row stale.
		return s.ForceTransition(order.ID, snapStatus, detail)
	case StatusReshuffling:
		// A reshuffle can run for minutes; a restart inside it lands it.
		return s.ForceTransition(order.ID, StatusReshuffling, detail)
	default:
		return nil
	}
}
