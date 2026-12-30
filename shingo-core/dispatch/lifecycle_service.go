package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"shingocore/dispatch/plan"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

type lifecycleError struct {
	Code   string
	Detail string
	Err    error
	// Touched names the nodes a refusal is about, whose current bins rows ride
	// the order.error (protocol.OrderError.Rows): a named bin not at its source
	// names the source. Nil for every other refusal.
	Touched []string
}

func (e *lifecycleError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Detail
}

func lifecycleErr(code, detail string, err error) *lifecycleError {
	return &lifecycleError{Code: code, Detail: detail, Err: err}
}

// failedIn is the read or write of Core's that failed in err, what an order's
// refusal wraps, and nil where err is what Core found: nothing by that name, a
// window another order holds, a group whose setup has no place. A door answers
// the one "could not" and the other its sentence.
// PIN: TestDoors_AFaultIsNeverARefusal (www)
func failedIn(err error) error {
	if !plan.ReadFailed(err) || errors.Is(err, ErrWindowTaken) {
		return nil
	}
	if class, _ := classifyResolutionError(err); class == ResolutionStructural {
		return nil
	}
	return err
}

type LifecycleService struct {
	db          *store.DB
	backend     fleet.Backend
	emitter     Emitter
	resolver    NodeResolver
	binManifest *service.BinManifestService
	// pure is the Dispatcher's planner (dispatch/plan): the intake destination
	// and its overflow are chosen there. Set by NewDispatcher.
	pure  *plan.Planner
	debug func(string, ...any)

	// futility is the rate-per-tuple detector (futility.go). nil = disabled,
	// which is the default until a plant turns it on in YAML; every method on
	// it is nil-safe.
	futility *FutilityDetector

	// serves answers whether Core can carry out a kind of order, so intake can
	// refuse one it cannot before writing anything down. It is the planner's
	// own registry, reached through a closure because the planner is built
	// after this service. nil means every type is admitted, which is what a
	// LifecycleService constructed on its own in a test gets.
	serves func(protocol.OrderType) bool
}

func newLifecycleService(db *store.DB, backend fleet.Backend, emitter Emitter, resolver NodeResolver, binManifest *service.BinManifestService, debug func(string, ...any)) *LifecycleService {
	return &LifecycleService{db: db, backend: backend, emitter: emitter, resolver: resolver, binManifest: binManifest, debug: debug}
}

func (s *LifecycleService) dbg(format string, args ...any) {
	if s.debug != nil {
		s.debug(format, args...)
	}
}

// CreateInboundOrder issues the order a station sent. decide is the planner's
// question for this order, asked after the ref-checks and before the INSERT so
// the pick rides the row (orders.plan; B3's first item); nil asks nothing.
func (s *LifecycleService) CreateInboundOrder(stationID string, p *protocol.OrderRequest, decide decideFunc) (*orders.Order, string, *lifecycleError) {
	// A move may name its one bin (createInbound).
	var cart *bins.Bin
	if p.OrderType == OrderTypeMove && p.BinID > 0 {
		var err error
		if cart, err = s.db.GetBin(p.BinID); err != nil {
			return nil, "", lifecycleErr("internal_error", fmt.Sprintf("read bin %d: %v", p.BinID, err), err)
		}
		if cart == nil {
			lerr := lifecycleErr(string(protocol.TermNoSourceBin),
				(&NotAtSourceError{BinID: p.BinID, Source: p.SourceNode}).Error(), nil)
			lerr.Touched = []string{p.SourceNode}
			return nil, "", lerr
		}
		// A person's lock refuses the move. A window's hold does not: the cart
		// is behind it only until the PUSH, and its move waits for that.
		if cart.Locked && !cart.OnHold() {
			return nil, "", lifecycleErr(string(protocol.TermNoSourceBin), fmt.Sprintf("bin %s is locked", cart.Label), nil)
		}
		// Loaded or cleared since the person pressed (protocol.OrderRequest.Epoch).
		if cart.LoadEnded(p.Epoch) {
			return nil, "", cartLifecycleErr(&BinChangedError{cart.ChangedSentence()}, p.SourceNode)
		}
	}
	return s.createInbound(stationID, p, cart, decide, func(order *orders.Order, need Need, pl plan.Plan) (Taken, error) {
		return s.issue(order, need, pl)
	})
}

// decideFunc is the planner's question for an order about to be issued; cart is
// the bin its door read for it, nil for none. With an error the order is not
// issued: a read that failed, or a window's cart with no way out (tripPlan).
type decideFunc func(order *orders.Order, payloadCode string, cart *bins.Bin) (plan.Plan, error)

// writeFunc issues an admitted order in a transaction and leaves order as
// written.
type writeFunc func(order *orders.Order, need Need, p plan.Plan) (Taken, error)

// createInbound is a station's plain order from its request to its projection.
// cart is the bin it is for, as its door read it, nil for none; write is the
// transaction it is issued in: its own, or that of the act it goes with
// (Dispatcher.TapWindow).
func (s *LifecycleService) createInbound(stationID string, p *protocol.OrderRequest, cart *bins.Bin, decide decideFunc, write writeFunc) (*orders.Order, string, *lifecycleError) {
	payloadCode := p.PayloadCode
	// Wire-protocol normalization: edge may send OrderTypeRetrieve + RetrieveEmpty=true.
	// Promote that pair to the canonical OrderTypeRetrieveEmpty so downstream code
	// dispatches on a single field. p.PayloadDesc stays the operator's note.
	orderType := p.OrderType
	if p.RetrieveEmpty && p.OrderType == OrderTypeRetrieve {
		orderType = OrderTypeRetrieveEmpty
	}
	// Refuse a kind of order Core cannot carry out before anything exists. It is
	// asked of the planner, not a list kept here, since a planner may be
	// registered at runtime; and after the retrieve_empty promotion, since the
	// promoted type is what gets planned.
	// PIN: TestHandleOrderRequest_UnknownType
	if s.serves != nil && !s.serves(orderType) {
		return nil, "", lifecycleErr(string(protocol.TermUnknownType),
			fmt.Sprintf("unknown order type: %s", orderType), nil)
	}
	// A move carries one bin (one robot, one bin_id on the row), so it is
	// stored as 1 whatever the Edge's screen let an operator type: the order
	// screen prints the number. Only a move: a retrieve's count is the Edge's to
	// declare, and the batch path reads it to decide how many orders to create.
	quantity := p.Quantity
	if orderType == OrderTypeMove {
		quantity = 1
	}
	// Intake site 1 of 3 for the demand grain. Stamped from the envelope here,
	// where the sender's statement is in hand, not inferred later from a NULL.
	originID, originClass := classifyInboundOrigin(p.OriginID, p.OriginClass, stationID, p.OrderUUID)
	// THE SENDER IS SPLIT ONCE, HERE: a Core actor's name (a Core page's
	// envelope) is the order's requested_by and leaves its station blank;
	// anything else is the station's uid. Everything after reads the two
	// fields, or Requester for who asked.
	stationUID, requestedBy := domain.SplitRequester(stationID)
	order := &orders.Order{
		EdgeUUID:        p.OrderUUID,
		StationUID:      stationUID,
		RequestedBy:     requestedBy,
		OrderType:       orderType,
		Status:          StatusPending,
		Quantity:        quantity,
		SourceNode:      p.SourceNode,
		DeliveryNode:    p.DeliveryNode,
		Priority:        p.Priority,
		PayloadDesc:     p.PayloadDesc,
		PayloadCode:     payloadCode,
		SkipAutoConfirm: p.SkipAutoConfirm,
		// The sourcing intent, stamped as data at intake so the finder and
		// scanner read it, not the type.
		SourceIntent: SourceIntentForType(orderType),
		OriginID:     originID,
		OriginClass:  originClass,
		// The press the order serves, as the station named it: read by the
		// decision below (a strict kanban admits the presses it supports) and
		// stored.
		ProcessNode: p.ProcessNode,
		// The height the empty is wanted at, as the station stated it: read by
		// the decision below and stored, so every find of the order reads it.
		Want: p.Want,
	}
	// A move may name its one bin, and is then issued for it: the issue holds
	// that cart softly (Need.Cart) while it stands on the source
	// (reservations.NamedBinSQL), so a parked move keeps its cart and the pick
	// is that cart. A station's move is a person's act, so it takes a stranger's
	// pending hold out loud. Another type's named bin is ignored.
	named := cart != nil && p.BinID == cart.ID
	if named {
		order.NamedBinID = &cart.ID
	}
	// A station sending the bin to containment asks for its quality hold with the
	// move, and one sending a verified bin out of it asks for the hold's end
	// (Need.Hold): the issue writes it on the cart in its own transaction.
	// Without a cart there is nothing to hold.
	var hold *store.HoldMark
	if named && (p.QualityHoldBy != "" || p.QualityRelease) {
		hold = &store.HoldMark{Bin: cart.ID, At: order.SourceNode, By: p.QualityHoldBy, Release: p.QualityHoldBy == "",
			Epoch: p.Epoch, HoldAt: p.HoldAt}
	}
	// Issued once admission has checked. The need is what the station stated,
	// with the delivery as admission resolved it; the plan is the pick, when the
	// decision found one.
	var taken Taken
	if lerr := s.admit(order, cart, func() error {
		var pl plan.Plan
		if decide != nil {
			var err error
			if pl, err = decide(order, payloadCode, cart); err != nil {
				return err
			}
		}
		need := Need{
			Type:            orderType,
			Station:         order.StationUID,
			RequestedBy:     order.RequestedBy,
			Ref:             order.EdgeUUID,
			Quantity:        order.Quantity,
			Priority:        order.Priority,
			Desc:            order.PayloadDesc,
			PayloadCode:     order.PayloadCode,
			OriginID:        order.OriginID,
			OriginClass:     order.OriginClass,
			ProcessNode:     order.ProcessNode,
			StationKnows:    true,
			Source:          order.SourceNode,
			Delivery:        order.DeliveryNode,
			SkipAutoConfirm: order.SkipAutoConfirm,
			Hold:            hold,
			By:              Person(stationID),
			Want:            order.Want,
		}
		if named {
			need.Cart = cart.ID
			// And its drop, when one carrier's at a time (OneCarrierAt): its window from
			// its issue (Need.Window; holdWindow). The settled drop is pl.Dest, else the
			// node the station named by its own name; one the gate held (no plan), named
			// in dot notation or not read is held by its acquire (holdPosition).
			drop := pl.Dest
			var held bool
			var err error
			if drop == nil && pl.Outcome == plan.OutcomeFound {
				if drop, err = s.db.GetNodeByDotName(order.DeliveryNode); err != nil || drop.Name != order.DeliveryNode {
					drop = nil
				}
			}
			if err == nil {
				held, err = OneCarrierAt(s.db, drop)
			}
			if err != nil {
				log.Printf("dispatch: move %s holds no window at its issue: %v", order.EdgeUUID, err)
			}
			if held {
				need.Window, need.Delivery = drop, ""
			}
		}
		var err error
		taken, err = write(order, need, pl)
		if errors.Is(err, store.ErrLoadChanged) { // since the door read it: say what it holds now
			if now, rerr := s.db.GetBin(cart.ID); rerr == nil && now != nil {
				cart = now
			}
		}
		return cartRefusal(err, cart, order.SourceNode)
	}); lerr != nil {
		return nil, "", lerr
	}
	s.failTakenForCart(taken, order, cart)
	s.logWindowTaken(taken, order)
	// Emitted here, not in admit, with the raw wire values (p.OrderType,
	// p.DeliveryNode): the event reports receipt of what the sender said, and a
	// Core-born order has no sender. AdmitCoreAsk emits its own;
	// TestCensus_OrderReceivedAtBirth states each door's answer.
	s.emitter.EmitOrderReceived(order.ID, order.EdgeUUID, stationID, p.OrderType, payloadCode, p.DeliveryNode)
	// The hold the issue wrote pushes the containment snapshot, as the hold door's
	// write does (PayloadService.SetBinHold).
	if hold != nil {
		s.emitter.EmitBinHeld(hold.Bin)
	}
	// The sending Edge already has this row, and it is projected back anyway:
	// real traffic on the projection path, where a bug shows as a redundant
	// update, not a missing order. The applier upserts by UUID, and an Edge
	// applies the projected status only when its version is newer, so a late
	// projection changes nothing.
	s.projectOrder(order)
	return order, payloadCode, nil
}

// projectOrder pushes an order's row down to the station that owns it: its
// requester, so a Core actor's order is projected to the actor's name, as it
// was when the actor sat in the station column (a row no Edge reads).
//
// SCOPE IS DEFINED BY admission (admit), on purpose. Every order admitted through that
// body projects, and nothing else does — compound children and complex orders
// stay out, because a child is a step of a parent the Edge already knows about
// and complex orders were excluded by name. Tying the scope to a function rather
// than to a list means a new door that wants projection gets it by routing
// through admission, which is where it belongs anyway.
func (s *LifecycleService) projectOrder(order *orders.Order) {
	if order == nil || order.Requester() == "" {
		return
	}
	s.emitter.ProjectOrder(order.Requester(), ProjectionFor(order))
}

// admit is the wire-free middle of order intake: validate the payload, resolve
// a synthetic delivery node, issue the row (write, the door's own issue), and
// stamp the destination's resolution, so a Core-originated order is admitted
// by the same body as a wire one. Wire normalization, origin classification and
// the received event stay outside. Not every door admits: testdb.IssueDoors
// lists them all, and four route through here.
// PIN: TestCensus_Issuers
// cart is the bin the door already read for the order, nil for none.
func (s *LifecycleService) admit(order *orders.Order, cart *bins.Bin, write func() error) *lifecycleError {
	destNode, lerr := s.checkOrderRefs(order)
	if lerr != nil {
		return lerr
	}
	resolvedAt, lerr := s.resolveSyntheticDestination(order, destNode, cart)
	if lerr != nil {
		return lerr
	}
	if err := write(); err != nil {
		// A move its cart refuses is refused here with nothing written.
		if lerr := cartLifecycleErr(err, order.SourceNode); lerr != nil {
			return lerr
		}
		// A window the issue would hold (Need.Window) that another order holds:
		// nothing was written, and the refusal names the window. The error rides
		// along, so a Core ask's caller can tell a lost window from a fault and go
		// on to its next one.
		if errors.Is(err, ErrWindowTaken) {
			return lifecycleErr(string(protocol.TermClaimFailed), err.Error(), err)
		}
		return lifecycleErr("internal_error", err.Error(), err)
	}
	// The selector's clock reading, written after the row exists: the stamp
	// cannot ride the INSERT without threading a diagnostic column through
	// the hot read path. Logged and swallowed: it is the burial tripwire's
	// input, and an order must not fail over it.
	if !resolvedAt.IsZero() {
		if err := s.db.StampDestinationResolved(order.ID, resolvedAt); err != nil {
			log.Printf("dispatch: stamp destination-resolved for order %d: %v "+
				"(the burial tripwire falls back to fleet-commit for this order)", order.ID, err)
		}
	}
	// The pending→pending status write that stood here is gone. The order was
	// already at pending — the INSERT set it — and the write's only product was
	// the history row saying the order began, which orders.Create now writes in
	// the INSERT's own transaction for every door. Keeping it would have put a
	// second `pending` row on every wire-intake order.
	return nil
}

// issue writes the order in its own transaction (issueOwnTx), leaves order as
// written, and returns what a person's issue took from strangers.
func (s *LifecycleService) issue(order *orders.Order, need Need, p plan.Plan) (Taken, error) {
	built, taken, err := issueOwnTx(s.db, need, p)
	if err != nil {
		return Taken{}, err
	}
	*order = *built
	return taken, nil
}

// cartLifecycleErr is the refusal a station reads for an order its cart refused
// (cartRefusal): the sentence it shows, with the source's row beside it. nil for
// any other error.
func cartLifecycleErr(err error, source string) *lifecycleError {
	var away *NotAtSourceError
	var held *CartHeldError
	var changed *BinChangedError
	code, detail := protocol.TermNoSourceBin, ""
	switch {
	case errors.As(err, &away):
		detail = away.Error()
	case errors.As(err, &changed):
		detail = changed.Error()
	case errors.As(err, &held):
		code, detail = protocol.TermClaimFailed, held.Error()
	default:
		return nil
	}
	lerr := lifecycleErr(string(code), detail, nil)
	lerr.Touched = []string{source}
	return lerr
}

// cartRefusal is the station's sentence for an issue its cart refused: the bin
// has left the source the station read (reservations.ErrNotTheNamedBin, the
// hold statement's at-source test), it is not what the person saw
// (store.MarkHoldTx), or a robot's order holds it (a confirmed hold,
// reservations.ErrReservationConflict). Any other error, and an order for no
// cart, passes through.
func cartRefusal(err error, cart *bins.Bin, source string) error {
	switch {
	case cart == nil || err == nil:
		return err
	case errors.Is(err, store.ErrLoadChanged):
		return &BinChangedError{cart.ChangedSentence()}
	case errors.Is(err, store.ErrHoldChanged):
		return &BinChangedError{cart.HeldAgainSentence()}
	case errors.Is(err, reservations.ErrNotTheNamedBin):
		return &NotAtSourceError{BinID: cart.ID, Label: cart.Label, Source: source}
	case errors.Is(err, reservations.ErrReservationConflict):
		held := &CartHeldError{BinID: cart.ID, Label: cart.Label}
		if cart.ClaimedBy != nil {
			held.Holder = *cart.ClaimedBy
		}
		return held
	}
	return err
}

// failTakenForCart ends, by name, the orders for one cart whose soft hold a
// person's issue took (Taken.Named): re-finding them would carry whatever bin
// stands at their node now, not the one they were for. The other holders were
// un-pointed and re-find on their next pass.
func (s *LifecycleService) failTakenForCart(taken Taken, by *orders.Order, cart *bins.Bin) {
	for _, id := range taken.Named {
		o, err := s.db.GetOrder(id)
		if err != nil || o == nil || protocol.IsTerminal(o.Status) {
			continue
		}
		detail := fmt.Sprintf("bin %s was taken by order #%d (a station's move)", cart.Label, by.ID)
		if err := s.Fail(o, o.Requester(), "bin_taken", detail); err != nil {
			log.Printf("dispatch: order %d lost bin %s to order %d and could not be ended: %v", o.ID, cart.Label, by.ID, err)
		}
	}
}

// logWindowTaken names the order whose pending hold on the window a station's
// move took. That order was told its new wait (slot-taken) by the take's own
// write, in the issue's transaction (issueOwnTx).
func (s *LifecycleService) logWindowTaken(taken Taken, by *orders.Order) {
	if taken.Window == 0 {
		return
	}
	log.Printf("dispatch: order %d (a station's move) took %s from order %d's pending hold — "+
		"order %d is told slot-taken", by.ID, by.DeliveryNode, taken.Window, taken.Window)
}

// checkOrderRefs answers whether the things an order names exist. It reads and
// writes nothing, so any door may call it. It hands back the delivery node it
// looked up, so a caller that resolves a synthetic destination does not query
// twice. A blank delivery node is not an error (a complex order's last dropoff
// may be deferred): nil with no error means nothing was named, or that the read of
// it failed. A failed read refuses nothing: the order is issued as it names things,
// and its acquire asks again. PIN: TestDoor_AFailedStatementEndsNoNewOrder (engine)
func (s *LifecycleService) checkOrderRefs(order *orders.Order) (*nodes.Node, *lifecycleError) {
	if order.PayloadCode != "" {
		if _, err := s.db.GetPayloadByCode(order.PayloadCode); readFailed(err) {
			log.Printf("dispatch: order %s is taken with its payload %q unread: %v", order.EdgeUUID, order.PayloadCode, err)
		} else if err != nil {
			return nil, lifecycleErr("payload_error", fmt.Sprintf("payload %q not found", order.PayloadCode), err)
		}
	}
	if order.DeliveryNode == "" {
		return nil, nil
	}
	destNode, err := s.db.GetNodeByDotName(order.DeliveryNode)
	if readFailed(err) {
		log.Printf("dispatch: order %s is taken with its destination %q unread: %v", order.EdgeUUID, order.DeliveryNode, err)
		return nil, nil
	}
	if err != nil {
		return nil, lifecycleErr("invalid_node", fmt.Sprintf("delivery node %q not found", order.DeliveryNode), err)
	}
	return destNode, nil
}

// binTypeAtIntake names what an order is about to place, where the resolver's
// own lookup cannot: before the INSERT the order has no id, bin row or
// reservation. Three sources, by certainty: the kanban episode behind the
// origin; the order's own bin, when the door chose one; the source node when
// it holds exactly one carrier (the scanner claims that very bin moments
// later). Unknown comes with its reason, which the resolver logs against the
// group.
// Scar: dispatch-intake-bin-type-blind-spot
func (s *LifecycleService) binTypeAtIntake(order *orders.Order) binresolver.BinTypeStatement {
	if order.OriginID != "" {
		id, err := s.db.KanbanBinTypeIDForOrigin(order.OriginID)
		if err != nil {
			s.dbg("intake: kanban bin type for origin %s unreadable (%v)", order.OriginID, err)
		} else if id != nil {
			return binresolver.KnownBinType(*id)
		}
	}
	if cart, err := order.OnlyBin(); err == nil && cart != nil {
		if bin, err := s.db.GetBin(*cart); err == nil && bin != nil {
			return binresolver.KnownCarrier(bin)
		}
	}
	if bin := plan.BinAtNode(s.db, order.SourceNode); bin != nil {
		return binresolver.KnownCarrier(bin)
	}
	return binresolver.UnknownBinType(fmt.Sprintf(
		"intake: order not yet persisted, no bin named, and source %q does not hold exactly one carrier",
		order.SourceNode))
}

// resolveSyntheticDestination points a delivery node that names a group at one
// of its children by rewriting order.DeliveryNode. Wire intake only: a complex
// order's steps already name its concrete nodes, and its final dropoff is
// rewritten from this field at dispatch, so running this on one would re-aim a
// robot mid-route. It returns when the store-slot selector approved this
// destination (zero when no choice was made): the burial tripwire's question
// "could the selector have seen this claim".
func (s *LifecycleService) resolveSyntheticDestination(order *orders.Order, destNode *nodes.Node, cart *bins.Bin) (time.Time, *lifecycleError) {
	if destNode == nil || !destNode.IsSynthetic || s.resolver == nil {
		return time.Time{}, nil
	}
	requested := order.DeliveryNode

	// The carrier type the level keeper's origin names makes this a typed
	// resolve: a group's positions can accept one type and not another, and a
	// level cap evaluates per type. A failed read resolves untyped, as every
	// order did before.
	var carrier binresolver.BinTypeStatement
	if cart != nil {
		carrier = binresolver.KnownCarrier(cart)
	} else {
		carrier = s.binTypeAtIntake(order)
	}

	// A PUSH OFF AN UNLOADER'S WINDOW IS THE CHOOSER'S (plan.Planner.ChoosePush): Short,
	// not the cap, and the kanban's sources before its overflow. Nothing taking it
	// leaves the group's name on the order, which queues as a full group's does.
	if WindowPushShaped(order) && destNode.NodeTypeCode == protocol.NodeClassNGRP {
		if c := s.pure.ChoosePush(plan.PushAsk{Group: destNode, Source: order.SourceNode, Stated: carrier,
			Asker: digAskerFor(order)}); c.Applies {
			if c.Slot == nil {
				s.dbg("intake: nothing takes the push into %s — creating order against group so it queues: %v", requested, c.Err)
				return time.Time{}, nil
			}
			s.dbg("resolved push %s -> %s (%s)", requested, c.Slot.Name, c.Why)
			order.DeliveryNode = c.Slot.Name
			return clock.Now().UTC(), nil
		}
	}

	result, err := s.pure.StoreDestination(destNode, order.PayloadCode, carrier, digAskerFor(order))
	if err != nil {
		// A full group (ResolutionCapacity) does not fail the operator's
		// action: the synthetic destination stays, and the dropoff gate parks
		// the order in `queued` until a slot frees. So does one that did not read,
		// which is not known to be full: no overflow. A misconfiguration fails.
		class, _ := classifyResolutionError(err)
		if class == ResolutionTransient {
			log.Printf("dispatch: order %s is taken for group %s, which did not read: %v", order.EdgeUUID, requested, err)
			return time.Time{}, nil
		}
		if class != ResolutionCapacity {
			return time.Time{}, lifecycleErr("resolution_failed", fmt.Sprintf("cannot resolve synthetic node %s: %v", requested, err), err)
		}

		// A kanban at its level refuses the push; a configured overflow takes
		// it instead (Core-side: the Edge keeps naming the group). One hop, not
		// a chain. At admission, or parked and re-asked by the scanner's resolve
		// (resolveSyntheticDropoff); never redirected under a robot carrying it.
		if node, stamp, ok := s.tryOverflow(order, destNode, carrier); ok {
			s.dbg("intake: %s at level — overflowing to %s", requested, node)
			order.DeliveryNode = node
			return stamp, nil
		}

		s.dbg("intake: synthetic %s full — creating order against group so it queues: %v", requested, err)
		// NO STAMP, and it is the honest answer rather than an omission: nothing was
		// chosen. planMove resolves this order's destination at dispatch, where the
		// selector runs close enough to the commit that the fallback comparison is
		// the right one.
		return time.Time{}, nil
	}
	s.dbg("resolved synthetic %s -> %s", requested, result.Node.Name)
	order.DeliveryNode = result.Node.Name
	return clock.Now().UTC(), nil
}

// resolveIngestBin finds the bin an ingest should manifest. A manual or HTTP
// ingest carries a real BinLabel, looked up by name. A headless
// produce-finalize (the Edge's operator_produce.go) ships a blank label and the
// SourceNode, and Core resolves the bin from the node's contents, as it does
// for consume (FindEmptyCompatible*).
func (s *LifecycleService) resolveIngestBin(p *protocol.OrderIngestRequest) (*bins.Bin, *lifecycleError) {
	// Explicit bin id wins: the release-time produce manifest (Fix D) pins
	// the departing bin by the id Core seeded at delivery, because node-based
	// resolution can land on the freshly-indexed tote by processing time.
	if p.BinID != 0 {
		bin, err := s.db.GetBin(p.BinID)
		if err != nil || bin == nil {
			return nil, lifecycleErr("bin_error", fmt.Sprintf("ingest bin id %d not found", p.BinID), err)
		}
		return bin, nil
	}
	if p.BinLabel != "" {
		bin, err := s.db.GetBinByLabel(p.BinLabel)
		if err != nil {
			return nil, lifecycleErr("bin_error", fmt.Sprintf("bin %q not found", p.BinLabel), err)
		}
		return bin, nil
	}
	if p.SourceNode == "" {
		return nil, lifecycleErr("bin_error", "ingest carries neither bin_label nor source_node",
			errors.New("ingest: no bin identity"))
	}
	node, err := s.db.GetNodeByDotName(p.SourceNode)
	if err != nil || node == nil {
		return nil, lifecycleErr("invalid_node", fmt.Sprintf("ingest source node %q not found", p.SourceNode), err)
	}
	atNode, err := s.db.ListBinsByNode(node.ID)
	if err != nil {
		return nil, lifecycleErr("bin_error", fmt.Sprintf("list bins at node %q failed", p.SourceNode), err)
	}
	if len(atNode) == 0 {
		return nil, lifecycleErr("bin_error", fmt.Sprintf("no bin parked at node %q to ingest", p.SourceNode),
			errors.New("ingest: empty node"))
	}
	// A node can transiently hold the outgoing full and an incoming empty
	// mid-swap; manifest the one whose payload Edge just reported. Fall back to
	// the only/first bin (the freshly-filled produce bin carries no core-side
	// payload until this very ingest sets it, so the match misses on purpose).
	if p.PayloadCode != "" {
		for _, b := range atNode {
			if b.PayloadCode == p.PayloadCode {
				return b, nil
			}
		}
	}
	return atNode[0], nil
}

// ApplyIngestManifest records a produce-finalize on the target bin: an audited
// manifest write (manifest, UOP and confirm, through BinManifestService). It
// creates no order. The count is written as given: 0 is an empty bin, and a
// negative is refused before anything is read or written. station is the
// sender: the count is anchored at the row of its log the ingest names
// (LogEra, LogID), when it names one.
// PIN: TestApplyIngestManifest_ZeroIsEmptyNegativeRefused
// PIN: TestApplyIngestManifest_TheCountIsAnchoredAtTheRowItNames
func (s *LifecycleService) ApplyIngestManifest(station string, p *protocol.OrderIngestRequest) *lifecycleError {
	if p.Quantity < 0 {
		return lifecycleErr("invalid_quantity", fmt.Sprintf("ingest quantity %d is negative: a count is 0 or more", p.Quantity), nil)
	}
	tmpl, err := s.db.GetPayloadByCode(p.PayloadCode)
	if err != nil {
		return lifecycleErr("payload_error", fmt.Sprintf("payload %q not found", p.PayloadCode), err)
	}
	bin, binErr := s.resolveIngestBin(p)
	if binErr != nil {
		return binErr
	}
	// The epoch fence: a late ingest counts the life of the bin it was taken
	// from (the Edge stamps the epoch it counted under; absent, 0, is the
	// manual door). A lift is not a new life and ends no generation
	// (bins.LiftToTransitTx), so an ingest that reaches Core after the robot
	// took the bin is at the bin's generation.
	// PIN: TestS1bIngest_AnIngestAfterTheLiftAppliesAndOneAGenerationBehindIsRefused
	countedEpoch := p.BinEpoch
	if countedEpoch != 0 && bin.DeltaEpoch != countedEpoch {
		if err := s.binManifest.RecordIngestRefused(bin.ID, p.PayloadCode, bin.UOPRemaining,
			p.BinEpoch, bin.DeltaEpoch, p.Quantity); err != nil {
			log.Printf("dispatch: ingest refusal audit bin=%d: %v", bin.ID, err)
		}
		return lifecycleErr("stale_epoch", fmt.Sprintf("ingest for bin %d counted epoch %d; the bin is at epoch %d",
			bin.ID, p.BinEpoch, bin.DeltaEpoch), nil)
	}
	// The part is what the bin was counted as: a bound bin keeps the part its
	// first produce tick bound this life (strokes between a changeover's swap
	// and its cutover count under the outgoing style), an unbound one takes
	// the ingest's part.
	part := p.PayloadCode
	if countedEpoch != 0 && bin.PayloadCode != "" && bin.PayloadCode != p.PayloadCode {
		log.Printf("dispatch: ingest for bin %d names %s, but the bin was counted as %s this life — it keeps %s, count %d applies",
			bin.ID, p.PayloadCode, bin.PayloadCode, bin.PayloadCode, p.Quantity)
		part = bin.PayloadCode
		if tmpl, err = s.db.GetPayloadByCode(part); err != nil {
			return lifecycleErr("payload_error", fmt.Sprintf("payload %q not found", part), err)
		}
	}
	full := declaredFull(p, tmpl.UOPCapacity)
	var at *service.LogAnchor
	if p.LogEra != 0 || p.LogID != 0 {
		at = &service.LogAnchor{Station: station, Era: p.LogEra, ID: p.LogID}
	}
	// Set the manifest and confirm it in one transaction: a full bin that is
	// counted but unconfirmed is no drain or retrieve source. The epoch bump's
	// return is discarded (no Edge response here); the bump announces itself.
	if len(p.Manifest) > 0 {
		manifest := bins.Manifest{Items: make([]bins.ManifestEntry, len(p.Manifest))}
		for i, item := range p.Manifest {
			// item.Quantity is not carried: the bin manifest lists parts, and
			// the count is derived from uop_remaining (set just below from the
			// operator-measured p.Quantity) by protocol.ManifestItem's count
			// rule.
			manifest.Items[i] = bins.ManifestEntry{PartNumber: item.PartNumber}
		}
		manifestJSON, _ := json.Marshal(manifest)
		// The count is the measured one the Edge sent (p.Quantity, the seat's
		// count at the release), never tmpl.UOPCapacity: a finalized bin may
		// hold fewer than its standard pack, and 0 is an empty bin.
		uop := int(p.Quantity)
		if err := s.binManifest.RecordProducedBin(bin.ID, string(manifestJSON), part, uop, p.ProducedAt, full, at); err != nil {
			return lifecycleErr("internal_error", err.Error(), err)
		}
	} else {
		// Through the audited BinManifestService, so the initial fill lands in
		// bin_uop_ledger. No lines: the release-time ingest sends none, and the
		// count is the Edge's (Quantity), with 0 an empty bin.
		q := int(p.Quantity)
		if err := s.binManifest.RecordProducedBinFromTemplate(bin.ID, part, &q, p.ProducedAt, full, at); err != nil {
			return lifecycleErr("internal_error", err.Error(), err)
		}
	}

	loadedAtLabel := p.ProducedAt
	if loadedAtLabel == "" {
		loadedAtLabel = "(server time)"
	}
	s.dbg("ingest: manifest recorded + confirmed bin=%d payload=%s at %s loaded_at=%s",
		bin.ID, part, p.SourceNode, loadedAtLabel)
	return nil
}

// declaredFull is the ingest's declared-full stamp for recordProduced, nil when
// the ingest declares nothing (an older Edge, or any release that is not a
// station's FULL). The stamp is the booked part's own pack (uop_capacity, from
// the template ApplyIngestManifest holds), not the declared quantity: the bin
// is booked under the part it was counted as, which need not be the departing
// order's. Whether it stamps is stampDeclaredFullTx's call.
func declaredFull(p *protocol.OrderIngestRequest, pack int) *service.DeclaredFull {
	if p.DeclaredQty <= 0 {
		return nil
	}
	return &service.DeclaredFull{
		Pack: pack, DeclaredQty: int(p.DeclaredQty), DeclaredPart: p.PayloadCode,
		CalledBy: p.CalledBy, OrderUUID: p.OrderID, Node: p.SourceNode,
	}
}

// CancelOrder and ConfirmReceipt now live in lifecycle.go and route
// through the transition() driver against protocol.validTransitions.
// They preserve their original signatures for caller compatibility.

func (s *LifecycleService) PrepareRedirect(order *orders.Order, newDeliveryNode string) (*nodes.Node, *nodes.Node, error) {
	if order.VendorOrderID != "" {
		if err := s.backend.CancelOrder(order.VendorOrderID); err != nil {
			log.Printf("dispatch: cancel for redirect %s: %v", order.VendorOrderID, err)
		}
	}
	newDest, err := s.db.GetNodeByDotName(newDeliveryNode)
	if err != nil {
		return nil, nil, err
	}
	// The old destination is being left, so its slot goes back
	// (ReleaseSlotClaim: owner-scoped, coupled, idempotent); otherwise the
	// order holds a slot it will not visit, and the terminal release frees only
	// the new one. Only when the destination changes; logged, not returned.
	if oldDeliveryNode := order.DeliveryNode; oldDeliveryNode != "" && oldDeliveryNode != newDeliveryNode {
		if oldDest, oerr := s.db.GetNodeByDotName(oldDeliveryNode); oerr == nil && oldDest != nil {
			if rerr := s.db.ReleaseSlotClaim(oldDest.ID, order.ID); rerr != nil {
				log.Printf("dispatch: release order %d's hold on %s after a redirect to %s: %v "+
					"(the old slot stays held by an order that is not coming)",
					order.ID, oldDeliveryNode, newDeliveryNode, rerr)
			}
		}
	}
	if err := s.db.UpdateOrderDeliveryNode(order.ID, newDeliveryNode); err != nil {
		log.Printf("dispatch: update order %d delivery_node: %v", order.ID, err)
	}
	order.DeliveryNode = newDeliveryNode
	// A person named this drop: the selector's stamp goes, so the scanner never
	// sends it back to a group (Dispatcher.BackToGroupOnSlotBlock).
	if err := s.db.ClearDestinationResolved(order.ID); err != nil {
		log.Printf("dispatch: order %d redirected to %s keeps its old selector stamp: %v", order.ID, newDeliveryNode, err)
	}
	if order.SourceNode == "" {
		return nil, nil, errors.New("no source node for redirect")
	}
	sourceNode, err := s.db.GetNodeByDotName(order.SourceNode)
	if err != nil {
		return nil, nil, err
	}
	// No status write: the redirect gate admits only a pre-dispatch order, which
	// is already `pending` or `queued`, and its hand takes it to `dispatched`.
	return sourceNode, newDest, nil
}

// tryOverflow resolves a kanban's configured overflow destination and reports
// whether it found one and where. No overflow configured, a full overflow, or
// one that names a missing or unresolvable node: false, and the push parks
// holding its bin. A misconfigured overflow must not fail an order that would
// have queued. It re-resolves: the overflow is another group with its own
// algorithm, children and level.
func (s *LifecycleService) tryOverflow(order *orders.Order, group *nodes.Node, stated binresolver.BinTypeStatement) (string, time.Time, bool) {
	node, ok := s.pure.OverflowDestination(group, order.PayloadCode, stated, digAskerFor(order))
	if !ok {
		return "", time.Time{}, false
	}
	return node, clock.Now().UTC(), true
}
