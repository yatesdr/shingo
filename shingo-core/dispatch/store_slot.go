package dispatch

import (
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// ReserveStorageDropoff's refusal names its own cause, because three refusals
// that read alike as a bare error are three different waits:
//
//	CONTENDED    a carrier stands in the slot, or another order reserved it
//	             first. Clears when that carrier leaves. Genuine backpressure.
//	UNRESOLVED   the destination still names a GROUP and no child of it can
//	             take the bin. Clears when the group frees up — and the operator
//	             has to look at the group, not at any one slot.
//	UNREADABLE   a database read failed. Clears when the database answers, and
//	             NOTHING about the slot is known.
//
// The arm that refuses decides it (StorageDropoff.Cause); callers write it and
// do not re-derive it. The sentinels are wrapped so the message keeps the
// node, the count and the order id.

// ErrSlotContended marks a refusal caused by the slot being taken — a carrier
// standing in it, or another order's reservation. It is the one shape that is
// honest backpressure.
var ErrSlotContended = errors.New("store slot contended")

// ErrSlotUnreadable marks a refusal caused by a failed read rather than by any
// fact about the slot.
var ErrSlotUnreadable = errors.New("store slot state unreadable")

// errRead wraps a read failure so classification survives the message wrap. A
// nil err still yields a non-nil sentinel: the two call sites that use it both
// fire on `err != nil || node == nil`, and a missing node with no error is
// exactly as unreadable as an error is.
func errRead(err error) error {
	if err == nil {
		return ErrSlotUnreadable
	}
	return fmt.Errorf("%w: %v", ErrSlotUnreadable, err)
}

// StorageDropoff is one ReserveStorageDropoff decision: where the order is
// actually going, or why it cannot go yet and under which cause it parks.
//
// Node is non-nil exactly when Err is nil, and it is the SETTLED destination —
// a group resolved to a child, a store re-aimed off a dug lane. It is the only
// node a caller may use afterwards; the one it read before calling is stale.
type StorageDropoff struct {
	Node  *nodes.Node
	Cause QueueCause
	Err   error
}

// Refused reports whether the reserve failed. Callers park on true.
func (r StorageDropoff) Refused() bool { return r.Err != nil }

// causeForStorageDropoff maps a refusal to the cause its wait parks under.
//
// The default is the UNDETERMINED reading, not the contended one, and that
// direction is the whole point: an unrecognised refusal is a refusal nobody has
// classified, and calling it contention is a confident claim the code has not
// earned. CauseCapacityCheckFailed is the existing member of that family.
func causeForStorageDropoff(err error) QueueCause {
	switch {
	case IsSyntheticUnresolved(err):
		return CauseNGRPResolve
	case errors.Is(err, ErrSlotContended):
		return CauseStoreSlotContended
	default:
		return CauseCapacityCheckFailed
	}
}

// causeForGateRebind names why a release-time re-bind refused, from the typed
// error the callee produced: a contended slot and an unreadable read end
// differently, so they keep their own causes (CauseStoreSlotContended,
// CauseReadFailed) on the order row a board renders. It maps directly rather
// than through causeForStorageDropoff, whose default folds an unreadable read
// into CauseCapacityCheckFailed. The default, CauseGateRebindUnavailable, is
// reached when FindStoreSlotInLaneExcluding found nothing, the refusal that
// cause names. PIN: TestCauseForGateRebind_DefersToTheCallee
func causeForGateRebind(err error) QueueCause {
	switch {
	case err == nil:
		return CauseGateRebindUnavailable
	case errors.Is(err, ErrSlotContended):
		return CauseStoreSlotContended
	case errors.Is(err, ErrSlotUnreadable):
		return CauseReadFailed
	default:
		return CauseGateRebindUnavailable
	}
}

// claimStoreSlot secures node as a store order's destination slot through the
// reservation layer: a pending slot reservation is exclusive per node, so of
// two stores resolving the same slot the loser gets an error and requeues,
// keeping its bin. It reserves only, with no hard claim (ConfirmSlotClaim): a
// hard claim sets nodes.claimed_by, so the slot would look taken to sibling
// stores that must wait for a free slot rather than fail. The reservation is
// held for the order's life and released on completion. An occupancy guard
// refuses a slot that already holds a bin. A reservation the order already
// holds is reused, so a replay tick does not self-conflict.
// PIN: TestStoreDestinationSlot_ExactlyOneWins
func claimStoreSlot(db *store.DB, order *orders.Order, node *nodes.Node) error {
	return claimStoreSlotAs(db, order, node, false)
}

// claimStoreSlotAs is claimStoreSlot with the row's kind named: paper reserves
// it as a group drop's paper (reservations.GroupRoomTag), which a rank or a
// committed robot may take; otherwise the plain reserveSlot row. The same one
// INSERT either way. A row the order already holds is kept as it is.
func claimStoreSlotAs(db *store.DB, order *orders.Order, node *nodes.Node, paper bool) error {
	if node == nil {
		return fmt.Errorf("store order %d: nil destination node", order.ID)
	}
	// Occupancy guard: never dispatch a store into an occupied single-bin node.
	cnt, err := db.CountBinsByNode(node.ID)
	if err != nil {
		// UNREADABLE IS NOT CONTENDED. The caller parks either way, but under
		// different causes and with different releasers: a contended slot clears
		// when a carrier leaves, and an unreadable one clears when the database
		// answers. Collapsing them told an operator to go and look at a slot that
		// was probably empty.
		return fmt.Errorf("store order %d: count bins at %s: %w", order.ID, node.Name, errRead(err))
	}
	if cnt > 0 {
		return fmt.Errorf("%w: store slot %s occupied (%d bin(s))", ErrSlotContended, node.Name, cnt)
	}
	// Cross-order exclusivity via a pending slot reservation. Owner-aware: reuse
	// one this order already holds so a replay tick doesn't self-conflict.
	if orderHoldsSlotReservation(db, order.ID, node.ID) {
		return nil
	}
	reserve := db.ReserveSlot
	if paper {
		reserve = db.ReserveGroupRoom
	}
	if err := reserve(node.ID, order.ID); err != nil {
		// ErrReservationConflict here means another store already reserved this
		// slot — the caller requeues and waits, and that IS contention. A hard DB
		// error is likewise not safe to dispatch on, but it is a different wait
		// with a different releaser, so the two are tagged apart rather than
		// surfaced as one.
		if errors.Is(err, reservations.ErrReservationConflict) {
			return fmt.Errorf("%w: reserve store slot %s for order %d: %v",
				ErrSlotContended, node.Name, order.ID, err)
		}
		return fmt.Errorf("reserve store slot %s for order %d: %w", node.Name, order.ID, errRead(err))
	}
	return nil
}

// orderHoldsSlotReservation reports whether orderID already holds a slot
// reservation on nodeID (the owner-aware reuse the replay path needs).
func orderHoldsSlotReservation(db *store.DB, orderID, nodeID int64) bool {
	rows, err := db.ListReservationsByOrder(orderID)
	if err != nil {
		return false
	}
	for _, r := range rows {
		if r.Kind == reservations.KindSlot && r.NodeID == nodeID {
			return true
		}
	}
	return false
}

// isStorageDropoff is storageDropoffOf for a node named by its dot-name: a
// storage slot a plain order exclusively occupies (a STOR node, or a child of a
// LANE or an NGRP). A missing or unreadable node is not one.
func isStorageDropoff(db nodeReads, deliveryNode string) bool {
	if deliveryNode == "" {
		return false
	}
	node, err := db.GetNodeByDotName(deliveryNode)
	storage, _ := storageDropoffOf(db, node)
	return err == nil && storage
}

// holdPosition is the acquire's hold on a plain order's drop
// (ReserveStorageDropoff): after the plain-path full gate passes, a drop that
// is one carrier's at a time (OneCarrierAt: a storage slot or a loader's
// window) is held reserve-only via claimStoreSlotAs; a line or a consume point
// holds nothing. It is node-driven, not type-driven, and takes no hard claim
// (the hand does, DispatchHand). A row the order already holds is kept, so a
// window held from its issue (Need.Window) passes, though a carrier standing
// on the drop still refuses it as contended. A group drop's row is tagged
// GroupRoomTag (plainGroupDrop), where the plain path keeps the group it chose
// from until its plan is written.
func holdPosition(db *store.DB, order *orders.Order, at settleRead) error {
	if order.DeliveryNode == "" {
		return nil // no dest — nothing to hold
	}
	if at.node == nil {
		// Not readable is not a position to hold here; the caller's
		// settle-read reports it with the order's id.
		return nil
	}
	held, lane := oneCarrierGiven(db, at.node, at.storage, at.lane)
	if !held {
		return nil // line / consume point — nothing to hold
	}
	return claimStoreSlotAs(db, order, at.node, plainGroupDrop(order, lane))
}

// OneCarrierAt is holdPosition's rule for a node in hand: a drop there is one
// carrier's at a time when it is a storage dropoff (storageDropoffOf) or a
// loader's window (its home row, GetLoaderHomeByPositionNode), and the lane it
// stands in comes with it. Exported for the doors that declare their window at
// issue (Need.Window): the station's move of its settled drop
// (CreateInboundOrder) and the engine's carried-bin recovery. The home is read
// only for a node that is not storage; an unreadable home row answers not a
// window. The complex family asks the storage half only (slotNeedsOver): a
// swap's evac leg names a loader's home as its drop, and whether a complex
// step's hold on a window would deadlock an evac and its supply is not known.
func OneCarrierAt(db *store.DB, node *nodes.Node) (bool, *nodes.Node) {
	storage, lane := storageDropoffOf(db, node)
	return oneCarrierGiven(db, node, storage, lane)
}

// oneCarrierGiven is OneCarrierAt with its storage half already answered for
// node (storageDropoffOf's storage and lane), so a caller holding that answer
// reads only the loader home, and only for a node that is not storage.
func oneCarrierGiven(db *store.DB, node *nodes.Node, storage bool, lane *nodes.Node) (bool, *nodes.Node) {
	if storage {
		return true, lane
	}
	if node == nil || node.IsSynthetic {
		return false, nil
	}
	home, err := db.GetLoaderHomeByPositionNode(node.ID)
	return err == nil && home != nil, nil
}

// storageDropoffOf reports whether a node in hand is a storage dropoff, the one
// rule every storage question asks (the plain hold, the hand, the complex
// family's slot reserve and final-drop capacity gate, the dug-lane re-aim),
// and the lane the node stands in (nil for a flat child or a top-level node):
// one read, the parent's. A storage dropoff is a STOR-typed node or a child of
// a LANE or an NGRP; an unreadable parent answers by the type alone. It does
// not cover staging: a staging node is a parentless STATION Core cannot tell
// from a line, and gating lines re-creates a deadlock
// (reserveComplexDestination), so a complex plan's author declares a staging
// drop exclusive instead (protocol.ComplexOrderStep.ExclusiveSlot).
func storageDropoffOf(db nodeReads, node *nodes.Node) (storage bool, lane *nodes.Node) {
	if node == nil || node.IsSynthetic {
		return false, nil
	}
	stor := node.NodeTypeCode == protocol.NodeClassSTOR
	if node.ParentID == nil {
		return stor, nil
	}
	parent, err := db.GetNode(*node.ParentID)
	if err != nil || parent == nil {
		return stor, nil
	}
	switch parent.NodeTypeCode {
	case protocol.NodeClassLANE:
		return true, parent
	case protocol.NodeClassNGRP:
		return true, nil
	}
	return stor, nil
}

// settleRead is a plain order's destination as one settle reads it: the node by
// its dot-name, nil when the read failed, and storageDropoffOf's answer for it.
// The settle reads it once and hands it to the dug-lane check, the hold and the
// back-to-group arm (settleDropoff).
type settleRead struct {
	node    *nodes.Node
	storage bool
	lane    *nodes.Node
}

// dropAt is the settle's read of the destination named name: held when the
// resolve already read that node, else by its dot-name (no read for no name),
// then its storage answer, one read of the parent. A failed read is a nil node;
// the settle asks again and reports it with the order's id, as it always did.
func dropAt(db *store.DB, name string, held *nodes.Node) settleRead {
	at := settleRead{node: held}
	if held == nil && name != "" {
		at.node, _ = db.GetNodeByDotName(name)
	}
	at.storage, at.lane = storageDropoffOf(db, at.node)
	return at
}

// ReserveStorageDropoff is the scanner's hold on a plain order's destination
// before a fleet dispatch (holdPosition). A non-nil error means the position is
// not (yet) the order's: the caller requeues and waits, keeping its bin. It
// also settles the destination (a group resolved to a child, a store re-aimed
// off a dug lane) and returns it: the returned node is where the order is
// going and the only one a caller may use. A window held from issue is
// re-aimed only where any drop would be (a slot in a lane); one outside any
// lane waits for its window. PIN: TestDig_TakesAnAsksWindowOnlyByRank
func (d *Dispatcher) ReserveStorageDropoff(order *orders.Order) StorageDropoff {
	return d.settleDropoff(order, d.resolveSyntheticDropoff)
}

// ReserveChosenPush is ReserveStorageDropoff for a push whose slot the scanner's gate
// arm already chose (ChooseWindowPush): the same re-aim, hold and back-to-group, and
// no second resolve.
func (d *Dispatcher) ReserveChosenPush(order *orders.Order, slot *nodes.Node) StorageDropoff {
	return d.settleDropoff(order, func(o *orders.Order) (*nodes.Node, error) { return nil, d.aimStoreAt(o, slot.Name) })
}

// settleDropoff is the settle with its resolve named. resolve hands back the
// destination node it read when it left the order aimed there, else nil. The
// destination is read once after the resolve, with its storage answer
// (dropAt), and handed to the dug-lane check, the hold and the back-to-group
// arm; a step that re-aims the order reads the new destination.
func (d *Dispatcher) settleDropoff(order *orders.Order, resolve func(*orders.Order) (*nodes.Node, error)) StorageDropoff {
	refuse := func(err error) StorageDropoff {
		return StorageDropoff{Cause: causeForStorageDropoff(err), Err: err}
	}
	asked := order.DeliveryNode
	held, err := resolve(order)
	if err != nil {
		return refuse(err)
	}
	resolved := order.DeliveryNode != asked
	at := dropAt(d.db, order.DeliveryNode, held)
	if d.redirectStoreOffDugLane(order, at) {
		at = dropAt(d.db, order.DeliveryNode, nil)
	}
	if err := holdPosition(d.db, order, at); err != nil {
		// A slot lost to a race goes back to its group, as does a group drop's paper
		// (a slot intake settled, or one a rank took): aimed at the group again, the
		// next pass resolves afresh instead of waiting on one slot a winner's bin may
		// fill for good. Two reads, only on a contended slot.
		if errors.Is(err, ErrSlotContended) {
			if resolved {
				d.aimBackAtGroup(order, nil, asked)
			} else if slot, group := groupOfPlainDrop(order, at); group != "" {
				d.aimBackAtGroup(order, slot, group)
			}
		}
		return refuse(err)
	}
	node := at.node
	if node == nil {
		node, err = d.db.GetNodeByDotName(order.DeliveryNode)
	}
	if err != nil {
		return refuse(fmt.Errorf("read settled destination %q for order %d: %w",
			order.DeliveryNode, order.ID, errRead(err)))
	}
	if node == nil {
		return refuse(fmt.Errorf("settled destination %q for order %d does not exist: %w",
			order.DeliveryNode, order.ID, ErrSlotUnreadable))
	}
	return StorageDropoff{Node: node}
}

// aimBackAtGroup sends a plain order back to group, so its next look chooses
// afresh instead of waiting on a slot it cannot have: its own paper on slot
// goes first (a bin landed there, and the row would hold a slot nobody is
// coming to), then its delivery_node. slot is nil when it holds no paper
// there. Reports whether the row now names group.
func (d *Dispatcher) aimBackAtGroup(order *orders.Order, slot *nodes.Node, group string) bool {
	if slot != nil {
		if rErr := d.db.ReleaseSlotReservation(slot.ID, order.ID); rErr != nil {
			log.Printf("dispatch: order %d could not let go of %s: %v", order.ID, slot.Name, rErr)
		}
	}
	if uErr := d.db.UpdateOrderDeliveryNode(order.ID, group); uErr != nil {
		log.Printf("dispatch: order %d lost slot %s and could not be aimed back at %s: %v",
			order.ID, order.DeliveryNode, group, uErr)
		return false
	}
	order.DeliveryNode = group
	return true
}

// BackToGroupOnSlotBlock is the scanner's answer to a plain order its gate
// parks on the slot it names (dropoff-occupied or dropoff-inflight): when
// Core's picker chose that slot from a group (destination_resolved_at; a
// person's drop carries none, a redirect clears it), the order goes back to
// the group and chooses again, its stamp with it. A leg, a coordinated order,
// another cause or a node with no parent (a line) stays, the last before any
// read (block.Node). Returns the group, "" when it did not re-aim.
// PIN: TestBackToGroupOnSlotBlock_TheSlotCoreChoseGoesBackToItsGroup
// PIN: TestOverflow_OnlyAParkedPushPaysPerPass (engine; a line pays nothing)
func (d *Dispatcher) BackToGroupOnSlotBlock(order *orders.Order, block CapacityBlock) string {
	if order == nil || order.ParentOrderID != nil || order.Coordinated ||
		(block.Cause != CauseDropoffOccupied && block.Cause != CauseDropoffInflight) ||
		block.Node == nil || block.Node.ParentID == nil {
		return ""
	}
	if _, chosen, err := d.db.OrderDestinationResolvedAt(order.ID); err != nil || !chosen {
		return ""
	}
	cause := block.Cause
	at := dropAt(d.db, order.DeliveryNode, block.Node)
	group := groupOfSlot(d.db, at)
	if group == "" {
		return ""
	}
	slot := order.DeliveryNode
	if !d.aimBackAtGroup(order, at.node, group) {
		return ""
	}
	if err := d.db.ClearDestinationResolved(order.ID); err != nil {
		log.Printf("dispatch: order %d aimed back at %s keeps its old selector stamp: %v", order.ID, group, err)
	}
	log.Printf("dispatch: order %d waited on %s (%s), a slot Core chose from %s: aimed back at %s to choose again",
		order.ID, slot, cause, group, group)
	return group
}

// groupOfSlot is the group a storage slot stands in, through its lane or as
// the group's own child; "" for a node in no group.
func groupOfSlot(db nodeReads, at settleRead) string {
	if at.node == nil || !at.storage {
		return ""
	}
	if at.lane != nil {
		return at.lane.ParentName
	}
	if at.node.ParentID == nil {
		return ""
	}
	parent, err := db.GetNode(*at.node.ParentID)
	if err != nil || parent == nil || parent.NodeTypeCode != protocol.NodeClassNGRP {
		return ""
	}
	return parent.Name
}

// groupOfPlainDrop is the group a plain order's slot was chosen from, when its
// drop is a group drop (plainGroupDrop), with the slot; or nil and "". at is the
// destination as the settle read it.
func groupOfPlainDrop(order *orders.Order, at settleRead) (*nodes.Node, string) {
	if at.node == nil {
		return nil, ""
	}
	if plainGroupDrop(order, at.lane) {
		return at.node, at.lane.ParentName
	}
	return nil, ""
}

// SyntheticUnresolved is the refusal when a destination still names a synthetic
// node and no concrete child can be had (group full, every lane dug, or no
// children). It is a wait, not a failure: intake defers resolution when a group
// is full and queues the order on the promise dispatch resolves it, and a
// create naming the group is one the fleet rejects.
type SyntheticUnresolved struct {
	OrderID int64
	Group   string
	Err     error
}

func (s SyntheticUnresolved) Error() string {
	return fmt.Sprintf("order %d is aimed at %s, which names a set of positions rather than one, "+
		"and no child of it can take the bin: %v", s.OrderID, s.Group, s.Err)
}

func (s SyntheticUnresolved) Unwrap() error { return s.Err }

// IsSyntheticUnresolved reports whether err is an unresolved-group wait, so a
// caller can park under the cause that names it rather than one that blames the
// slot layer for a resolution that never ran.
func IsSyntheticUnresolved(err error) bool {
	var su SyntheticUnresolved
	return errors.As(err, &su)
}

// resolveSyntheticDropoff keeps the promise intake makes when it defers: a
// destination still naming a group (IsSynthetic: NGRP or LANE) is resolved to a
// child. It lives inside ReserveStorageDropoff because that is the one call
// every plain scanner path makes between reading the destination and
// dispatching. A group that refuses for room hands the order to the child its
// overflow destination would take, the one hop intake makes, asked on every
// pass. A window's push asks the chooser first (plan.Planner.ChoosePush). A
// concrete destination is handed back as read; nil when it re-aimed the order
// or read nothing. PIN: TestSettle_ResolvesASyntheticDestinationToAChild
func (d *Dispatcher) resolveSyntheticDropoff(order *orders.Order) (*nodes.Node, error) {
	if d.resolver == nil || order == nil || order.DeliveryNode == "" {
		return nil, nil
	}
	node, err := d.db.GetNodeByDotName(order.DeliveryNode)
	if err != nil || node == nil {
		// A read error is left to the settle-read below, which reports it with
		// the order id attached rather than swallowing it here.
		return nil, nil
	}
	if !node.IsSynthetic {
		return node, nil // the settle carries the node it would read again
	}
	stated := d.carrierOf(order, node.Name)
	if WindowPushShaped(order) && node.NodeTypeCode == protocol.NodeClassNGRP {
		if c := d.pure.ChoosePush(plan.PushAsk{Group: node, Source: order.SourceNode, Stated: stated,
			Asker: digAskerFor(order)}); c.Applies {
			if c.Slot == nil {
				return nil, SyntheticUnresolved{OrderID: order.ID, Group: order.DeliveryNode, Err: c.Err}
			}
			return nil, d.aimStoreAt(order, c.Slot.Name)
		}
	}
	choice, rErr := d.pure.StoreDrop(node, order.PayloadCode, stated, digAskerFor(order))
	if rErr == nil && choice.Slot == nil {
		rErr = fmt.Errorf("resolver returned no node")
	}
	if rErr == nil && !d.takeOfferedPaper(order, choice) {
		rErr = fmt.Errorf("no available slot in node group %s", node.Name)
	}
	slot := ""
	if rErr == nil {
		slot = choice.Slot.Name
	} else if class, _ := classifyResolutionError(rErr); class == ResolutionCapacity {
		slot, _ = d.pure.OverflowDestination(node, order.PayloadCode, stated, digAskerFor(order))
	}
	if slot == "" {
		return nil, SyntheticUnresolved{OrderID: order.ID, Group: order.DeliveryNode, Err: rErr}
	}
	return nil, d.aimStoreAt(order, slot)
}

// aimStoreAt is the settle's one re-aim: a group's order aimed at the child chosen
// for it.
func (d *Dispatcher) aimStoreAt(order *orders.Order, slot string) error {
	if uErr := d.db.UpdateOrderDeliveryNode(order.ID, slot); uErr != nil {
		return fmt.Errorf("order %d resolved %s to %s but delivery_node could not be written: %w",
			order.ID, order.DeliveryNode, slot, uErr)
	}
	d.dbg("store: order %d resolved group %s -> %s at dispatch", order.ID, order.DeliveryNode, slot)
	order.DeliveryNode = slot
	return nil
}

// takeOfferedPaper makes the take the one chooser offered a plain store at
// acquiring (taken by rank: offered only when the group has no free slot and
// the asker outranks a never-sent holder): the holder's row goes, it is told,
// and the slot is this order's paper (takeGroupRoomByRank, re-checked under
// lock). True when there was no take to make or it was made; false when the
// take was refused, and the store then waits as a full group does.
func (d *Dispatcher) takeOfferedPaper(order *orders.Order, choice plan.DropChoice) bool {
	if choice.Take == nil {
		return true
	}
	return d.takeGroupRoomByRank(order, choice.Slot)
}

// redirectStoreOffDugLane re-aims a store whose destination lane a dig took
// after the destination was chosen (selection already skips dig-locked lanes,
// ListChildNodesUnlocked), so it does not sit out the excavation beside an
// empty sibling lane. Only the slot reservation is released, never the bin
// hold: the finders exclude pending-reserved bins owner-blind, so a dropped
// bin hold would double-source. A drop a person named (no-demand) is left
// alone and waits; a cancel-return's slot, chosen by policy, is re-aimed. Every
// doubt leaves the order as it was. at is the destination as the settle read
// it; it reports whether it re-aimed the order.
// PIN: TestStoreRedirect_DugLaneWithAFreeSibling_ReSelects
// PIN: TestStoreRedirect_LeavesAnOperatorsChoiceAlone
func (d *Dispatcher) redirectStoreOffDugLane(order *orders.Order, at settleRead) bool {
	if d.resolver == nil || order == nil ||
		(order.OriginClass == protocol.OriginClassNoDemand && order.RecoversOrderID == nil) {
		return false
	}
	if !at.storage {
		return false
	}
	node, lane := at.node, at.lane
	if lane == nil || lane.ParentID == nil {
		return false // not a lane slot, or a lane with no group to re-select within
	}
	if !d.laneLock.IsLocked(lane.ID) {
		return false // the ordinary case: the destination is still fine
	}
	group, err := d.db.GetNode(*lane.ParentID)
	if err != nil || group == nil {
		return false
	}

	// The resolver's candidate read drops dig-locked lanes, so this either comes
	// back with somewhere else or comes back empty — and empty means every lane in
	// the group is locked or full, which is the existing park.
	choice, err := d.pure.StoreDrop(group, order.PayloadCode,
		binresolver.UnknownBinType("dug-lane redirect: order holds no bin and no hold"), digAskerFor(order))
	if err != nil || choice.Slot == nil || choice.Slot.ID == node.ID {
		d.dbg("store: order %d is aimed at %s in dug lane %s and the group has nowhere else — waiting",
			order.ID, node.Name, lane.Name)
		return false
	}
	result := &binresolver.ResolveResult{Node: choice.Slot}
	// A STRANGER'S PAPER THE CHOOSER OFFERED is taken before the old hold goes,
	// take-before-release: a refused take leaves the order aimed where it was.
	if !d.takeOfferedPaper(order, choice) {
		return false
	}

	// Drop this order's row on the slot it is no longer going to, so whoever can
	// use the slot may. The delete names the order and the slot, whatever the
	// row's state. It meets only a pending row: this runs inside the order's
	// acquire, before the dispatch that confirms the slot, and every acquire and
	// pass holds the scan lock (fulfillment.Scanner's scanMu).
	if rErr := d.db.ReleaseSlotReservation(node.ID, order.ID); rErr != nil {
		d.dbg("store: order %d could not release its hold on %s (%v) — leaving it aimed there",
			order.ID, node.Name, rErr)
		return false
	}
	if uErr := d.db.UpdateOrderDeliveryNode(order.ID, result.Node.Name); uErr != nil {
		log.Printf("dispatch: order %d re-aimed off dug lane %s but delivery_node could not be "+
			"written (%v) — it keeps the old destination and waits", order.ID, lane.Name, uErr)
		return false
	}
	order.DeliveryNode = result.Node.Name
	log.Printf("dispatch: order %d re-aimed from %s to %s — a dig took lane %s after the destination "+
		"was chosen, and the group had somewhere else", order.ID, node.Name, result.Node.Name, lane.Name)
	return true
}

// ConfirmForDispatch is gone: the plain order's slot and bin confirm in its hand.

// confirmDropoffSlot hard-claims a storage slot for an order that is ALREADY
// dispatched: the gate release re-aiming a gate-staged order at a new slot
// (lane_gate_release.go). A pre-dispatch order confirms its slot in its hand
// (acquireHand) instead. Owner-idempotent: a slot this order already claims is
// confirmed in place via ConfirmSlotReservation; otherwise ConfirmSlotClaim runs
// the reservation-guarded hard claim (claim + confirm in one tx, NOT EXISTS bins
// seatbelt).
func (d *Dispatcher) confirmDropoffSlot(order *orders.Order, destNode *nodes.Node) error {
	if destNode.ClaimedBy != nil && *destNode.ClaimedBy == order.ID {
		// Already ours — confirm any still-pending reservation in place, no re-claim.
		return d.db.ConfirmSlotReservation(destNode.ID, order.ID)
	}
	return d.db.ConfirmSlotClaim(destNode.ID, order.ID, nil)
}

// RefuseStorageDropoffForTest builds the refusal a real ReserveStorageDropoff
// would return for err, so a test seam standing in for the Dispatcher
// classifies through the same mapper production uses (causeForStorageDropoff)
// and the fulfillment tests assert production behaviour, not the stub's.
func RefuseStorageDropoffForTest(err error) StorageDropoff {
	return StorageDropoff{Cause: causeForStorageDropoff(err), Err: err}
}
