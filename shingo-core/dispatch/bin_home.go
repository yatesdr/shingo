package dispatch

import (
	"errors"
	"fmt"
	"iter"
	"log"
	"slices"
	"strings"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/kanban"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// bin_home.go: where a bin goes home when its order is cut short, the one
// chooser, by the bin's process, in this order:
//
//  0. a bin on quality hold goes to the containment destination of the line
//     it was lifted off, else to where its order was taking it if that is no
//     line position (a station's quality-hold move), else nowhere: never
//     where a line would source it;
//  1. a set-aside bin whose plan brings it back where it was lifted goes back
//     there (a tool change's round trip), but onto a line position only when
//     its order was cancelled or its changeover was (redirectHome's toLine);
//  2. the by-contents arms RELEASE asks (dropByContents): another part's
//     outbound, a partial home, an empty's kanban;
//  3. a bin the order fetched (lifted off no line position) goes back where
//     the order first lifted it: a storage slot's group, a loader, a node;
//  4. a bin of a part contained at the line it was lifted off goes to that
//     line's containment destination, or nowhere;
//  5. its own process's places, any of its styles, by what it is (homeWalk);
//  6. nowhere: the caller leaves the bin where it is, on a robot's back or
//     where it was set down, and says why.

// homeOffer is one rule's answer: a place, by its node's name, with the audit
// note that goes with it; or none, node being "". no is why the place was
// refused: the whole of it with no node, else the words before the room
// check's own.
type homeOffer struct{ node, note, no string }

// BinHome is where bin goes home, carrier being the order it rode (nil when
// none is on record: only the declared walk runs, with no process its own).
// The string is the audit note, with what refused the bin before; the error is
// a refusal naming what each rule that applied tried.
// PIN: TestBinHome_EachRuleInItsOrder (engine)
func (d *Dispatcher) BinHome(bin *bins.Bin, carrier *orders.Order) (*nodes.Node, string, error) {
	return d.binHome(bin, carrier, true)
}

// binHome is BinHome; toLine false skips rule 1 for a bin lifted off a line
// position, which then goes by what it holds. A rule only offers a place
// (homeOffers): whether the bin can be set down there now is asked here, once,
// of every offer (dropAt), and a place that refuses it is passed over for the
// next. The carrier's own booking takes no room from the bin's planned last
// drop, nor the bin from the node it stands on.
func (d *Dispatcher) binHome(bin *bins.Bin, carrier *orders.Order, toLine bool) (*nodes.Node, string, error) {
	if bin == nil {
		return nil, "", errors.New("no bin")
	}
	_, planned, _ := cartTrip(carrier, bin.ID)
	var refused []string
	for o := range d.homeOffers(bin, carrier, toLine) {
		why := o.no
		if o.node != "" {
			var own *orders.Order
			if o.node == planned {
				own = carrier
			}
			n, room := d.dropAt(o.node, bin, own)
			if n != nil {
				return n, joinWhy(o.note, strings.Join(refused, "; ")), nil
			}
			why += room
		}
		if !slices.Contains(refused, why) {
			refused = append(refused, why)
		}
	}
	return nil, "", errors.New(strings.Join(refused, "; "))
}

// homeOffers is what each rule at the top of this file offers for the bin, in
// that order, the rules after 0 and 4 not asked. A rule reads nothing until
// every offer before it was refused.
func (d *Dispatcher) homeOffers(bin *bins.Bin, carrier *orders.Order, toLine bool) iter.Seq[homeOffer] {
	return func(yield func(homeOffer) bool) {
		lift, planned, asked := cartTrip(carrier, bin.ID)
		line := lift != "" && d.liftedOffLine(lift, carrier)
		if bin.QualityHold {
			if yield(d.containmentHome(bin, lift, line, "it is on quality hold")) && planned != "" && planned != lift &&
				!d.liftedOffLine(planned, nil) {
				yield(homeOffer{node: planned, note: "on quality hold, on to " + planned + ", where its order was taking it"})
			}
			return
		}
		if lift != "" && planned == lift && (toLine || !line) &&
			!yield(homeOffer{node: lift, note: "back on " + lift + ", which it was set aside from"}) {
			return
		}
		if carrier != nil && lift != "" && planned != "" {
			t, why := dropByContents(d.db, d.pure, carrier, bin, bin.UOPRemaining, lift, planned, asked,
				binresolver.KnownCarrier(bin))
			if t != "" && !yield(homeOffer{node: t, note: strings.TrimSuffix(why, ",")}) {
				return
			}
		}
		if lift != "" && !line {
			if o := d.backWhereLifted(lift, bin, carrier); o.node != "" && !yield(o) {
				return
			}
		}
		if line && bin.PayloadCode != "" {
			if c, err := containedAt(d.db, lift, bin.PayloadCode); err == nil && c {
				yield(d.containmentHome(bin, lift, line, bin.PayloadCode+" is contained at "+lift))
				return
			}
		}
		d.homeWalk(bin, carrier, yield)
	}
}

// SpareStays reports whether a bin the ended order o set down short is left
// where it stands: on the kept spot its own fetch names (plan.Step.SpareNode),
// the right spare for it (isSpare), which the next swap takes from there. Not
// when o ended to clear the line (endedToClear): the changeover decides what
// that spot holds. An error is a read that failed, and no answer.
// PIN: TestSetDownReturn_TheRightSpareStaysOnItsKeptSpot (engine)
// PIN: TestCancelCensus_WhereEachBinEnds (engine)
func (d *Dispatcher) SpareStays(o *orders.Order, binID int64) (bool, error) {
	var fetch resolvedStep
	steps, _ := decodeSteps(o.StepsJSON)
	for _, c := range o.Carts {
		if c.BinID == binID && c.PickStep != nil && *c.PickStep >= 0 && *c.PickStep < len(steps) &&
			steps[*c.PickStep].SpareNode != "" {
			fetch = steps[*c.PickStep]
		}
	}
	if fetch.SpareNode == "" {
		return false, nil
	}
	bin, err := d.db.GetBin(binID)
	if err != nil || bin.NodeName != fetch.SpareNode {
		return false, err
	}
	if clear, err := d.endedToClear(o); err != nil || clear {
		return false, err
	}
	return d.isSpare(bin, protocol.SpareKeepRequest{Line: o.ProcessNode, Empty: fetch.Empty,
		PayloadCode: resolvedStepPayload(fetch, o.PayloadCode)})
}

// endedToClear reports whether o was ended to clear its line: cancelled by a
// changeover's act (protocol.TermNotNeeded), or on its way home when Core gave
// up on it (RedirectedHome). A leg the pair rule took (protocol.TermPeerTerminal)
// ended for its partner's reason, whichever of the two the act came to first.
func (d *Dispatcher) endedToClear(o *orders.Order) (bool, error) {
	end, err := d.db.LatestOrderHistoryForStatus(o.ID, o.Status)
	if err == nil && end != nil && end.Code == string(protocol.TermPeerTerminal) {
		if o, err = d.db.GetOrderByUUID(o.SiblingOrderUUID); err == nil {
			end, err = d.db.LatestOrderHistoryForStatus(o.ID, o.Status)
		}
	}
	if err != nil {
		return false, err
	}
	return RedirectedHome(o) || (end != nil && end.Code == string(protocol.TermNotNeeded)), nil
}

// TakeHome is where a bin standing on a node goes when it is taken home with
// no order cut short: BinHome, handed the bin's last order on record that set
// it down where it stands (setDownBy). A spare a refill fetched goes back where
// the refill lifted it (rule 3), so whatever supplied it is where it returns; a
// bin no order on record set down there goes by what it is (rule 5).
// PIN: TestTakeHome_WhereEachBinOnAKeptSpotGoes (engine)
func (d *Dispatcher) TakeHome(bin *bins.Bin) (dest *nodes.Node, why string, err error) {
	if bin == nil || bin.NodeID == nil {
		return nil, "", errors.New("the bin stands on no node")
	}
	by, err := d.setDownBy(bin)
	if err != nil {
		return nil, "", fmt.Errorf("could not read the orders of %s: %v", bin.Label, err)
	}
	return d.BinHome(bin, by)
}

// setDownBy is the newest of the bin's last ten orders whose plan set it down
// on the node it stands on (a drop step there for it); nil when none did.
func (d *Dispatcher) setDownBy(bin *bins.Bin) (*orders.Order, error) {
	ords, err := d.db.ListOrdersByBin(bin.ID, 10)
	if err != nil {
		return nil, err
	}
	for _, o := range ords {
		for _, c := range o.Carts {
			if c.BinID == bin.ID && c.DropStep != nil && domain.StepNode(o, *c.DropStep) == bin.NodeName {
				return o, nil
			}
		}
	}
	return nil, nil
}

// cartTrip is where carrier first lifted the bin (its lowest pick step's node),
// where its plan sets it down last (its highest drop step's), and that drop as
// the plan asked for it (the group a slot was chosen from). A plain order's
// endpoints stand in for steps (domain.StepNode); no row names "" for each.
func cartTrip(carrier *orders.Order, binID int64) (lift, planned, asked string) {
	if carrier == nil {
		return "", "", ""
	}
	pick, drop := -1, -1
	for _, c := range carrier.Carts {
		if c.BinID != binID {
			continue
		}
		if c.PickStep != nil && (pick < 0 || *c.PickStep < pick) {
			pick = *c.PickStep
		}
		if c.DropStep != nil && *c.DropStep > drop {
			drop = *c.DropStep
		}
	}
	if pick >= 0 {
		lift = domain.StepNode(carrier, pick)
	}
	if drop >= 0 {
		planned, asked = domain.StepNode(carrier, drop), domain.StepNode(carrier, drop)
		if steps, ok := decodeSteps(carrier.StepsJSON); ok && drop < len(steps) {
			planned, asked = steps[drop].Node, authoredDrop(steps[drop])
		}
	}
	if lift == "" {
		lift = CartPickNode(carrier, binID)
	}
	return lift, planned, asked
}

// liftedOffLine reports whether a bin lifted at node was taken off a line
// position: the carrier's process node, or a position a claim names.
func (d *Dispatcher) liftedOffLine(node string, carrier *orders.Order) bool {
	if carrier != nil && node == carrier.ProcessNode {
		return true
	}
	line, err := d.db.IsLinePosition(node)
	if err != nil {
		log.Printf("dispatch: is %s a line position: %v (read as one)", node, err)
		return true
	}
	return line
}

// backWhereLifted is rule 3: a fetched bin back where the order first lifted
// it. A slot in a store group (directly or in a lane of it) goes back to the
// group, whose slot chooser picks; a loader's position to its loader; a core
// node to itself. No offer when the group or the loader has no slot for it.
func (d *Dispatcher) backWhereLifted(lift string, bin *bins.Bin, carrier *orders.Order) homeOffer {
	n, err := d.db.GetNodeByDotName(lift)
	if err != nil || n == nil {
		return homeOffer{}
	}
	src := n
	for hops := 0; hops < 2 && src.ParentID != nil && src.NodeTypeCode != protocol.NodeClassNGRP; hops++ {
		p, err := d.db.GetNode(*src.ParentID)
		if err != nil || p == nil {
			break
		}
		src = p
	}
	if src.NodeTypeCode == protocol.NodeClassNGRP {
		n = src
	}
	if n.NodeTypeCode == protocol.NodeClassNGRP {
		if dest, why := d.StoreInto(n, bin, carrier); dest != nil {
			return homeOffer{node: dest.Name, note: joinWhy("back to "+n.Name+", where it was fetched from", why)}
		}
		return homeOffer{}
	}
	if home, err := d.db.GetLoaderHomeByPositionNode(n.ID); err == nil && home != nil {
		if dest, why := d.storeIntoLoader(home, bin); dest != nil {
			return homeOffer{node: dest.Name, note: joinWhy("back to "+n.Name+"'s loader, where it was fetched from", why)}
		}
		return homeOffer{}
	}
	return homeOffer{node: n.Name, note: "back to " + n.Name + ", where it was fetched from"}
}

// dropAt is a single node the bin can be set down on now: enabled, not a
// robot's or Core's own, taking its carrier, with room, or the node the bin
// stands on already. The string says why not. own is the order whose set-down
// there is this bin's (its planned last drop), which takes no room from it; nil
// when name is another place.
// PIN: TestRedirectHome_TheActByWhereEachBinIs
func (d *Dispatcher) dropAt(name string, bin *bins.Bin, own *orders.Order) (*nodes.Node, string) {
	n, err := d.db.GetNodeByDotName(name)
	if err != nil || n == nil {
		return nil, name + " names no node Core knows"
	}
	if bin.NodeID != nil && *bin.NodeID == n.ID {
		return n, ""
	}
	if !n.Enabled || n.IsSynthetic {
		return nil, n.Name + " is not a place a bin is set down"
	}
	reads := &binresolver.FenceReads{DB: d.db}
	if ok, err := binresolver.CarrierAllowedAt(reads, n.ID, bin.BinTypeID); err != nil || !ok {
		return nil, n.Name + " does not take its carrier"
	}
	var ownID int64
	if own != nil {
		ownID = own.ID
	}
	if blocked, block := CheckDropoffCapacityForType(d.db, n.Name, ownID, binresolver.KnownCarrier(bin)); blocked {
		return nil, fmt.Sprintf("%s has no room (%s)", n.Name, block.Cause)
	}
	return n, ""
}

// containmentHome is what rules 0 and 4 offer: the containment destination of
// the line the bin was lifted off (store.DB.ContainmentRouteForNode), else a
// refusal. Either refusal starts with held, the reason the rule applies.
func (d *Dispatcher) containmentHome(bin *bins.Bin, lift string, line bool, held string) homeOffer {
	if !line {
		return homeOffer{no: held + ", and it was not lifted off a line that declares a containment destination"}
	}
	_, route, ambiguous, err := d.db.ContainmentRouteForNode(lift)
	if err != nil || ambiguous || route == "" {
		return homeOffer{no: held + ", and " + lift + " declares no one containment destination"}
	}
	dest, err := d.db.GetNodeByDotName(route)
	if err != nil || dest == nil {
		return homeOffer{no: held + ", and its containment destination " + route + " names no node Core knows"}
	}
	o := homeOffer{node: dest.Name, note: "to containment at " + route,
		no: held + ", and containment at " + route + " refused it: "}
	if dest.NodeTypeCode == protocol.NodeClassNGRP {
		slot, why := d.StoreInto(dest, bin, nil)
		if slot == nil {
			return homeOffer{no: o.no + why}
		}
		o.node, o.note = slot.Name, joinWhy(o.note, why)
	}
	return o
}

func joinWhy(tier, why string) string {
	if why == "" {
		return tier
	}
	return tier + "; " + why
}

// homeWalk is rule 5, the declared walk: it offers each HomeSources place with
// a slot for the bin (StoreInto), then refuses with a sentence naming every
// place that had none and why it said no.
func (d *Dispatcher) homeWalk(bin *bins.Bin, carrier *orders.Order, yield func(homeOffer) bool) {
	srcs, err := d.HomeSources(bin, carrier)
	switch {
	case err != nil:
		yield(homeOffer{no: fmt.Sprintf("could not read where %s is sourced from: %v", describeBinLoad(bin), err)})
		return
	case len(srcs) == 0 && bin.PayloadCode == "":
		yield(homeOffer{no: "no claim declares a place for an empty " + bin.BinTypeCode})
		return
	case len(srcs) == 0:
		yield(homeOffer{no: "no claim reports where " + bin.PayloadCode + " is sourced from"})
		return
	}
	var refusals []string
	for _, s := range srcs {
		if bin.PayloadCode == "" {
			if fenced, why := d.fencedFor(s.Node, carrier); fenced {
				refusals = append(refusals, s.Name+": "+why)
				continue
			}
		}
		dest, why := d.StoreInto(s.Node, bin, carrier)
		if dest == nil {
			refusals = append(refusals, s.Name+": "+why)
		} else if !yield(homeOffer{node: dest.Name,
			note: joinWhy("returned to "+s.Name+", a declared place for "+describeBinLoad(bin), why)}) {
			return
		}
	}
	if len(refusals) > 0 {
		yield(homeOffer{no: fmt.Sprintf("every place %s is sourced from refused it (%s)",
			describeBinLoad(bin), strings.Join(refusals, "; "))})
	}
}

// HomeSource is one place the plant sources this bin from, by the name the
// claim gave it, and the node that name resolves to (nil if it resolves to
// nothing, kept so the refusal can say so).
type HomeSource struct {
	Name string
	Node *nodes.Node
}

// HomeSources are the nodes a line will source this bin from, best first.
//
//	payload bin  the places the claims name for a full of the payload: a
//	             consume claim's inbound source, a produce claim's outbound
//	             (its finished fulls), the carrier's own process first, then
//	             styles running now, then by name (store.ReturnSourcesForPayload).
//	empty bin    the places the claims DECLARE empties of its bin type go to
//	             and come from, in the same order (store.EmptiesPlacesForBinType).
//
// NOT node_payloads. That table is a store RESTRICTION that defaults to allow,
// and no finder reads it to source: a bin put where it allows but no claim
// names is a bin no need will look for.
func (d *Dispatcher) HomeSources(bin *bins.Bin, carrier *orders.Order) ([]HomeSource, error) {
	own := ownProcessNodes(carrier)
	var names []string
	var err error
	if bin.PayloadCode != "" {
		names, err = d.db.ReturnSourcesForPayload(bin.PayloadCode, own)
	} else {
		names, err = d.db.EmptiesPlacesForBinType(bin.BinTypeID, own)
	}
	if err != nil {
		return nil, err
	}
	out := make([]HomeSource, 0, len(names))
	for _, name := range names {
		node, nerr := d.db.GetNodeByDotName(name)
		if nerr != nil {
			node = nil
		}
		out = append(out, HomeSource{Name: name, Node: node})
	}
	return out, nil
}

// fencedFor reports whether a declared empties place is a strict kanban that
// fences the carrier's process: the same admission the finder's tier 3 applies
// to a need naming that group (nodes.GroupFencesAsker). A place some claim
// declares, but that this process may not draw from, is a place the next empty
// need from this process would be turned away at. The asker is the process
// node the order names (ownProcessNodes); an order that names none is an
// outsider.
func (d *Dispatcher) fencedFor(src *nodes.Node, carrier *orders.Order) (bool, string) {
	if src == nil || src.NodeTypeCode != protocol.NodeClassNGRP {
		return false, ""
	}
	asker := ""
	if own := ownProcessNodes(carrier); len(own) > 0 {
		asker = own[0]
	}
	fenced, err := d.db.GroupFencesAsker(src.ID, asker)
	if err != nil {
		return true, "its fence could not be read"
	}
	if fenced {
		return true, "it is a strict group that does not support " + asker
	}
	return false, ""
}

// StoreInto answers whether this bin can be stored at that source now, and where: a
// concrete node chosen before any order exists, so a refusal is "no order",
// not an order parked on a group. With a node, the string is a note for the
// audit row ("" or the overflow hop); without one, the refusal. A lane is not
// a source: lines name node groups or loader positions, the config checks
// refuse a lane as a claim's source, and a bin set down in a sibling lane is
// one its line never finds. A cancelled cart of a kanban's loop goes where a
// push of it would (plan.Planner.ChoosePush: home first, then its sources);
// with none, the refusal is cancelledPushRefusal's.
// PIN: TestCancelReturn_WalkFallsToTheNextSourceAndALaneSourceIsRefused (engine)
// PIN: TestKanbanPin_ALoopCartLandsWithASlotFree (engine)
func (d *Dispatcher) StoreInto(src *nodes.Node, bin *bins.Bin, carrier *orders.Order) (*nodes.Node, string) {
	if src == nil {
		return nil, "it names no node Core knows"
	}
	if home, err := d.db.GetLoaderHomeByPositionNode(src.ID); err == nil && home != nil {
		return d.storeIntoLoader(home, bin)
	}
	group := src
	switch src.NodeTypeCode {
	case protocol.NodeClassNGRP:
	case protocol.NodeClassLANE:
		return nil, "a lane is not a source; name its group"
	default:
		return nil, "it is a single position, not a store group or a loader position"
	}
	// The slot is the planner's (plan.GroupStoreSlot), the group resolver the
	// level keeper and intake ask.
	stated := binresolver.KnownCarrier(bin)
	if carrier != nil {
		if c := d.ChooseCancelledPush(CartPickNode(carrier, bin.ID), group, stated); c.Applies {
			if c.Slot == nil {
				return nil, cancelledPushRefusal(group.Name, c)
			}
			return c.Slot, c.Why
		}
	}
	res, err := d.PlanGroupStoreSlot(group, bin.PayloadCode, stated)
	if err == nil && res != nil && res.Node != nil {
		return res.Node, ""
	}
	// A PLAIN GROUP'S OVERFLOW, ONE HOP, as any store into it does at intake
	// (LifecycleService.tryOverflow). Only that refusal holds: a group that is
	// full, or a fence that refuses this bin. A kanban has none.
	if !errors.Is(err, kanban.ErrAtLevel) {
		return nil, refusalText(err, "no slot in "+group.Name)
	}
	over, why := nodes.OverflowGroupOf(d.db, group)
	if over == nil {
		if why == "" {
			why = "it names no overflow"
		}
		return nil, group.Name + " is at its declared level and " + why
	}
	res, err = d.PlanGroupStoreSlot(over, bin.PayloadCode, stated)
	if err != nil || res == nil || res.Node == nil {
		return nil, fmt.Sprintf("%s is at its declared level; its overflow %s refused too: %s",
			group.Name, over.Name, refusalText(err, "no slot"))
	}
	return res.Node, group.Name + " at its declared level, overflowed to " + over.Name
}

// cancelledPushRefusal is StoreInto's refusal for a cancelled cart of a
// kanban's loop that the chooser found no slot for (plan.PushChoice): a door or
// a slot at it that it could not read (no RoomOnly) says so, a kanban switched
// off says it is not in use, and only a park for room says no slot of the
// kanban admits it.
// PIN: TestKanbanPin_APushWhoseDoorCannotBeReadSaysSo (engine)
// PIN: TestKanbanPin_ACancelReturnToAKanbanNotInUseSaysSo (engine)
// PIN: TestKanbanPin_ASourceShortWithNoSlotIsNotSaidToBeWhole (engine)
func cancelledPushRefusal(group string, c plan.PushChoice) string {
	switch {
	case !c.RoomOnly:
		return "could not read whether " + group + " or a source of it has a slot for it"
	case c.NotInUse:
		return group + " is not in use, and no source short of it has a slot for it"
	}
	return "no slot of " + group + " admits it, and no source short of it has a slot for it"
}

// storeIntoLoader is placeForLoader's reads for a source that is a loader's
// position: the loader's home for this payload when it is free and takes this
// carrier, else the first free buffer of the same loader. A loader position is
// held only from the order's acquire, so "free" here is
// CheckDropoffCapacityForType's answer at this instant, the same race
// placeForLoader lives with.
func (d *Dispatcher) storeIntoLoader(home *loaders.Home, bin *bins.Bin) (*nodes.Node, string) {
	l, err := d.db.GetLoader(home.LoaderID)
	if err != nil || l == nil || l.ArchivedAt != nil {
		return nil, "its loader is archived or unreadable"
	}
	members, err := d.db.ListLoaderHomes(l.ID)
	if err != nil {
		return nil, "its loader's positions could not be read"
	}
	// Whether a position takes this carrier is the one carrier question
	// (binresolver.CarrierAllowedAt) of the position's Allowed Bin Types, the
	// window's one carrier list. A list that cannot be read takes nothing.
	reads := &binresolver.FenceReads{DB: d.db}
	takes := func(m loaders.Home) bool {
		ok, err := binresolver.CarrierAllowedAt(reads, m.PositionNodeID, bin.BinTypeID)
		if err != nil {
			log.Printf("dispatch: home of %s: node %d's carrier list unreadable (%v); not offered",
				bin.Label, m.PositionNodeID, err)
			return false
		}
		return ok
	}
	free := func(m loaders.Home) *nodes.Node {
		n, nerr := d.db.GetNode(m.PositionNodeID)
		if nerr != nil || n == nil || !n.Enabled || !takes(m) {
			return nil
		}
		if blocked, _ := CheckDropoffCapacityForType(d.db, n.Name, 0, binresolver.KnownCarrier(bin)); blocked {
			return nil
		}
		return n
	}
	for _, m := range members {
		if m.Kind != loaders.HomeKindBuffer && (m.PayloadCode == "" || m.PayloadCode == bin.PayloadCode) {
			if n := free(m); n != nil {
				return n, ""
			}
		}
	}
	for _, m := range members {
		if m.Kind == loaders.HomeKindBuffer {
			if n := free(m); n != nil {
				return n, ""
			}
		}
	}
	return nil, fmt.Sprintf("loader %s has no free home or buffer for it", l.Name)
}

// ownProcessNodes: the nodes that make a claim "the carrier's own": the
// process node the order names (protocol.OrderRequest.ProcessNode), which
// every Edge authors. An order that names none has no own claims, and its cart
// goes where any claim declares it.
// PIN: TestOwnProcessNodes_TheOrdersPressIsTheWholeAnswer
func ownProcessNodes(o *orders.Order) []string {
	if o == nil || o.ProcessNode == "" {
		return nil
	}
	return []string{o.ProcessNode}
}

// CartPickNode is where o lifted the cart binID: the pick step of its newest
// row for that cart (domain.StepNode). A row in hand from birth has no pick
// node, and an order with no row for the cart names none: o.SourceNode, then.
func CartPickNode(o *orders.Order, binID int64) string {
	for i := len(o.Carts) - 1; i >= 0; i-- {
		c := o.Carts[i]
		if c.BinID != binID {
			continue
		}
		if c.PickStep != nil {
			if n := domain.StepNode(o, *c.PickStep); n != "" {
				return n
			}
		}
		break
	}
	return o.SourceNode
}

func describeBinLoad(bin *bins.Bin) string {
	if bin.PayloadCode == "" {
		return "an empty " + bin.BinTypeCode
	}
	return bin.PayloadCode
}

func refusalText(err error, fallback string) string {
	if err != nil {
		return err.Error()
	}
	return fallback
}
