package dispatch

import (
	"cmp"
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
// check's own. err is a read the rule failed on, whatever it offers: it is the
// search's answer when nothing else is (ErrHomeUnread).
type homeOffer struct {
	node, note, no string
	err            error
}

// ErrHomeUnread marks a home that was not found where a read failed: a place was
// passed over for it, so whether the bin has a home is not known. Whoever asked
// asks again, and tells nobody that the bin has nowhere to go.
var ErrHomeUnread = errors.New("could not read where it goes")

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
	var unread error
	for o := range d.homeOffers(bin, carrier, toLine) {
		why := o.no
		unread = cmp.Or(unread, o.err)
		if o.node != "" {
			var own *orders.Order
			if o.node == planned {
				own = carrier
			}
			n, room, err := d.dropAt(o.node, bin, own)
			unread = cmp.Or(unread, err)
			if n != nil {
				return n, joinWhy(o.note, strings.Join(refused, "; ")), nil
			}
			why += room
		}
		if why != "" && !slices.Contains(refused, why) {
			refused = append(refused, why)
		}
	}
	if unread != nil {
		return nil, "", fmt.Errorf("%s: %w: %w", strings.Join(refused, "; "), ErrHomeUnread, unread)
	}
	return nil, "", errors.New(strings.Join(refused, "; "))
}

// homeOffers is what each rule at the top of this file offers for the bin, in
// that order, the rules after 0 and 4 not asked. A rule reads nothing until
// every offer before it was refused. A read that fails takes a place out of the
// rule and no more: its offer names no node, and the search goes on.
func (d *Dispatcher) homeOffers(bin *bins.Bin, carrier *orders.Order, toLine bool) iter.Seq[homeOffer] {
	return func(yield func(homeOffer) bool) {
		passed := func(err error) bool { return err == nil || yield(homeOffer{err: err}) }
		lift, planned, asked := cartTrip(carrier, bin.ID)
		line, err := d.liftedOffLine(lift, carrier)
		if !passed(err) {
			return
		}
		if bin.QualityHold {
			if !yield(d.containmentHome(bin, lift, line, "it is on quality hold")) || planned == "" || planned == lift {
				return
			}
			if line, err := d.liftedOffLine(planned, nil); passed(err) && !line {
				yield(homeOffer{node: planned, note: "on quality hold, on to " + planned + ", where its order was taking it"})
			}
			return
		}
		if lift != "" && planned == lift && (toLine || !line) &&
			!yield(homeOffer{node: lift, note: "back on " + lift + ", which it was set aside from"}) {
			return
		}
		if carrier != nil && lift != "" && planned != "" {
			t, why, err := dropByContents(d.db, d.pure, carrier, bin, bin.UOPRemaining, lift, planned, asked,
				binresolver.KnownCarrier(bin))
			if (t != "" || err != nil) && !yield(homeOffer{node: t, note: strings.TrimSuffix(why, ","), err: err}) {
				return
			}
		}
		if lift != "" && !line {
			if o := d.backWhereLifted(lift, bin, carrier); (o.node != "" || o.err != nil) && !yield(o) {
				return
			}
		}
		if line && bin.PayloadCode != "" {
			c, err := containedAt(d.db, lift, bin.PayloadCode)
			if !passed(err) {
				return
			}
			if c {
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
		return nil, "", fmt.Errorf("the orders of %s: %w: %w", bin.Label, ErrHomeUnread, err)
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

// cartTrip is where carrier first lifted the bin (its lowest pick step's node; for
// a bin a person had set down for it, the node the plan as sent lifts it at),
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
	steps, _ := decodeSteps(carrier.StepsJSON)
	if pick >= 0 {
		lift = domain.StepNode(carrier, pick)
		if pick < len(steps) && steps[pick].Takes == protocol.TakesOwn {
			sent := plan.AsSent(steps)
			if at := plan.FirstLift(sent, plan.SentAt(steps, pick)); at >= 0 {
				lift = sent[at].Node
			}
		}
	}
	if drop >= 0 {
		planned, asked = domain.StepNode(carrier, drop), domain.StepNode(carrier, drop)
		if drop < len(steps) {
			planned, asked = steps[drop].Node, authoredDrop(steps[drop])
		}
	}
	if lift == "" {
		lift = CartPickNode(carrier, binID)
	}
	return lift, planned, asked
}

// liftedOffLine reports whether a bin lifted at node was taken off a line
// position: the carrier's process node, or a position a claim names. "" is
// neither. An error is a read that failed, with the node read as a line's.
func (d *Dispatcher) liftedOffLine(node string, carrier *orders.Order) (bool, error) {
	if node == "" {
		return false, nil
	}
	if carrier != nil && node == carrier.ProcessNode {
		return true, nil
	}
	line, err := d.db.IsLinePosition(node)
	if err != nil {
		log.Printf("dispatch: is %s a line position: %v (read as one)", node, err)
		return true, err
	}
	return line, nil
}

// backWhereLifted is rule 3: a fetched bin back where the order first lifted
// it. A slot in a store group (directly or in a lane of it) goes back to the
// group, whose slot chooser picks; a loader's position to its loader; a core
// node to itself. No offer when the group or the loader has no slot for it.
func (d *Dispatcher) backWhereLifted(lift string, bin *bins.Bin, carrier *orders.Order) homeOffer {
	n, err := d.db.GetNodeByDotName(lift)
	if err != nil || n == nil {
		return homeOffer{err: readFailure(err)}
	}
	src := n
	for hops := 0; hops < 2 && src.ParentID != nil && src.NodeTypeCode != protocol.NodeClassNGRP; hops++ {
		p, perr := d.db.GetNode(*src.ParentID)
		if perr != nil || p == nil {
			err = readFailure(perr)
			break
		}
		src = p
	}
	if src.NodeTypeCode == protocol.NodeClassNGRP {
		n = src
	}
	if n.NodeTypeCode == protocol.NodeClassNGRP {
		dest, why, serr := d.StoreInto(n, bin, carrier)
		if dest != nil {
			return homeOffer{node: dest.Name, note: joinWhy("back to "+n.Name+", where it was fetched from", why)}
		}
		return homeOffer{err: serr}
	}
	home, herr := d.db.GetLoaderHomeByPositionNode(n.ID)
	if herr == nil && home != nil {
		dest, why, serr := d.storeIntoLoader(home, bin)
		if dest != nil {
			return homeOffer{node: dest.Name, note: joinWhy("back to "+n.Name+"'s loader, where it was fetched from", why)}
		}
		return homeOffer{err: cmp.Or(err, serr)}
	}
	return homeOffer{node: n.Name, note: "back to " + n.Name + ", where it was fetched from", err: cmp.Or(err, readFailure(herr))}
}

// dropAt is a single node the bin can be set down on now: enabled, not a
// robot's or Core's own, taking its carrier, with room, or the node the bin
// stands on already. The string says why not, and the error is a read that
// failed. own is the order whose set-down there is this bin's (its planned last
// drop), which takes no room from it; nil when name is another place.
// PIN: TestRedirectHome_TheActByWhereEachBinIs
func (d *Dispatcher) dropAt(name string, bin *bins.Bin, own *orders.Order) (*nodes.Node, string, error) {
	n, err := d.db.GetNodeByDotName(name)
	switch {
	case plan.ReadFailed(err):
		return nil, name + " could not be read", err
	case err != nil, n == nil:
		return nil, name + " names no node Core knows", nil
	case bin.NodeID != nil && *bin.NodeID == n.ID:
		return n, "", nil
	case !n.Enabled || n.IsSynthetic:
		return nil, n.Name + " is not a place a bin is set down", nil
	}
	reads := &binresolver.FenceReads{DB: d.db}
	if ok, err := binresolver.CarrierAllowedAt(reads, n.ID, bin.BinTypeID); err != nil {
		return nil, "whether " + n.Name + " takes its carrier could not be read", err
	} else if !ok {
		return nil, n.Name + " does not take its carrier", nil
	}
	var ownID int64
	if own != nil {
		ownID = own.ID
	}
	if blocked, block := CheckDropoffCapacityForType(d.db, n.Name, ownID, binresolver.KnownCarrier(bin)); blocked {
		return nil, fmt.Sprintf("%s has no room (%s)", n.Name, block.Cause), block.Err
	}
	return n, "", nil
}

// containmentHome is what rules 0 and 4 offer: the containment destination of
// the line the bin was lifted off (store.DB.ContainmentRouteForNode), else a
// refusal. Either refusal starts with held, the reason the rule applies. Rule 0's
// is live with no containment set up: the carrier rule holds a bin too
// (store.HoldBinForCarrierRule), and that bin is not to be sent on as stock.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (d *Dispatcher) containmentHome(bin *bins.Bin, lift string, line bool, held string) homeOffer {
	if !line {
		return homeOffer{no: held + ", and it was not lifted off a line that declares a containment destination"}
	}
	_, route, ambiguous, err := d.db.ContainmentRouteForNode(lift)
	if err != nil {
		return homeOffer{no: held + ", and where " + lift + " sends contained bins could not be read", err: err}
	}
	if ambiguous || route == "" {
		return homeOffer{no: held + ", and " + lift + " declares no one containment destination"}
	}
	dest, err := d.db.GetNodeByDotName(route)
	if plan.ReadFailed(err) {
		return homeOffer{no: held + ", and its containment destination " + route + " could not be read", err: err}
	}
	if err != nil || dest == nil {
		return homeOffer{no: held + ", and its containment destination " + route + " names no node Core knows"}
	}
	o := homeOffer{node: dest.Name, note: "to containment at " + route,
		no: held + ", and containment at " + route + " refused it: "}
	if dest.NodeTypeCode == protocol.NodeClassNGRP {
		slot, why, err := d.StoreInto(dest, bin, nil)
		if slot == nil {
			return homeOffer{no: o.no + why, err: err}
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
// a slot for the bin (storeAt), then refuses with a sentence naming every
// place that had none and why it said no, and the first that did not read.
func (d *Dispatcher) homeWalk(bin *bins.Bin, carrier *orders.Order, yield func(homeOffer) bool) {
	srcs, err := d.HomeSources(bin, carrier)
	switch {
	case err != nil:
		yield(homeOffer{no: fmt.Sprintf("could not read where %s is sourced from: %v", describeBinLoad(bin), err), err: err})
		return
	case len(srcs) == 0 && bin.PayloadCode == "":
		yield(homeOffer{no: "no claim declares a place for an empty " + bin.BinTypeCode})
		return
	case len(srcs) == 0:
		yield(homeOffer{no: "no claim reports where " + bin.PayloadCode + " is sourced from"})
		return
	}
	var refusals []string
	var unread error
	for _, s := range srcs {
		dest, why, err := d.storeAt(s, bin, carrier)
		if dest == nil {
			refusals = append(refusals, s.Name+": "+why)
			unread = cmp.Or(unread, err)
		} else if !yield(homeOffer{node: dest.Name,
			note: joinWhy("returned to "+s.Name+", a declared place for "+describeBinLoad(bin), why)}) {
			return
		}
	}
	if len(refusals) > 0 {
		yield(homeOffer{no: fmt.Sprintf("every place %s is sourced from refused it (%s)",
			describeBinLoad(bin), strings.Join(refusals, "; ")), err: unread})
	}
}

// storeAt is StoreInto for one declared place, an empty's fence asked first.
func (d *Dispatcher) storeAt(s HomeSource, bin *bins.Bin, carrier *orders.Order) (*nodes.Node, string, error) {
	if s.Err != nil {
		return nil, "it could not be read", s.Err
	}
	if bin.PayloadCode == "" {
		if why, err := d.fencedFor(s.Node, carrier); why != "" {
			return nil, why, err
		}
	}
	return d.StoreInto(s.Node, bin, carrier)
}

// HomeSource is one place the plant sources this bin from, by the name the
// claim gave it, and the node that name resolves to (nil if it resolves to
// nothing, kept so the refusal can say so; Err is then the read, if it failed).
type HomeSource struct {
	Name string
	Node *nodes.Node
	Err  error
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
		out = append(out, HomeSource{Name: name, Node: node, Err: readFailure(nerr)})
	}
	return out, nil
}

// fencedFor is why a declared empties place takes no cart of the carrier's
// process, "" when it does: it is a strict kanban that fences the process, the same
// admission the finder's tier 3 applies to a need naming that group
// (nodes.GroupFencesAsker), or its fence did not read. A place some claim declares,
// but that this process may not draw from, is a place the next empty need from this
// process would be turned away at. The asker is the process node the order names
// (ownProcessNodes); an order that names none is an outsider.
func (d *Dispatcher) fencedFor(src *nodes.Node, carrier *orders.Order) (string, error) {
	if src == nil || src.NodeTypeCode != protocol.NodeClassNGRP {
		return "", nil
	}
	asker := ""
	if own := ownProcessNodes(carrier); len(own) > 0 {
		asker = own[0]
	}
	fenced, err := d.db.GroupFencesAsker(src.ID, asker)
	if err != nil {
		return "its fence could not be read", err
	}
	if fenced {
		return "it is a strict group that does not support " + asker, nil
	}
	return "", nil
}

// StoreInto answers whether this bin can be stored at that source now, and where:
// a concrete node chosen before any order exists. With a node, the string is a
// note for the audit row ("" or the overflow hop). Without one it is the refusal,
// and the error is the first read that failed behind it: the place was then not
// found full, and the caller asks again. A lane is not a source: lines name node
// groups or loader positions, the config checks refuse a lane as a claim's source,
// and a bin set down in a sibling lane is one its line never finds. A cancelled
// cart of a kanban's loop goes where a push of it would (plan.Planner.ChoosePush:
// home first, then its sources), or is refused as cancelledPushRefusal says.
// PIN: TestCancelReturn_WalkFallsToTheNextSourceAndALaneSourceIsRefused (engine)
// PIN: TestKanbanPin_ALoopCartLandsWithASlotFree (engine)
// PIN: TestTakeHome_WhereEachBinOnAKeptSpotGoes (engine)
func (d *Dispatcher) StoreInto(src *nodes.Node, bin *bins.Bin, carrier *orders.Order) (*nodes.Node, string, error) {
	if src == nil {
		return nil, "it names no node Core knows", nil
	}
	home, unread := d.db.GetLoaderHomeByPositionNode(src.ID)
	if unread == nil && home != nil {
		return d.storeIntoLoader(home, bin)
	}
	unread = readFailure(unread)
	group := src
	switch src.NodeTypeCode {
	case protocol.NodeClassNGRP:
	case protocol.NodeClassLANE:
		return nil, "a lane is not a source; name its group", unread
	default:
		if unread != nil {
			return nil, "whether it is a loader position could not be read", unread
		}
		return nil, "it is a single position, not a store group or a loader position", nil
	}
	// The slot is the planner's (plan.GroupStoreSlot), the group resolver the
	// level keeper and intake ask.
	stated := binresolver.KnownCarrier(bin)
	if carrier != nil {
		if c := d.ChooseCancelledPush(CartPickNode(carrier, bin.ID), group, stated); c.Applies {
			if c.Slot == nil {
				if !c.RoomOnly {
					unread = cmp.Or(unread, c.Err)
				}
				return nil, cancelledPushRefusal(group.Name, c), unread
			}
			return c.Slot, c.Why, nil
		}
	}
	res, err := d.PlanGroupStoreSlot(group, bin.PayloadCode, stated)
	if err == nil && res != nil && res.Node != nil {
		return res.Node, "", nil
	}
	unread = cmp.Or(unread, plan.Unanswered(err))
	// A PLAIN GROUP'S OVERFLOW, ONE HOP, as any store into it does at intake
	// (LifecycleService.tryOverflow). Only that refusal holds: a group that is
	// full, or a fence that refuses this bin. A kanban has none.
	if !errors.Is(err, kanban.ErrAtLevel) {
		return nil, refusalText(err, "no slot in "+group.Name), unread
	}
	over, why, err := nodes.OverflowGroupOf(d.db, group)
	if over == nil {
		if why == "" {
			why = "it names no overflow"
		}
		return nil, group.Name + " is at its declared level and " + why, cmp.Or(unread, err)
	}
	res, err = d.PlanGroupStoreSlot(over, bin.PayloadCode, stated)
	if err != nil || res == nil || res.Node == nil {
		return nil, fmt.Sprintf("%s is at its declared level; its overflow %s refused too: %s",
			group.Name, over.Name, refusalText(err, "no slot")), cmp.Or(unread, plan.Unanswered(err))
	}
	return res.Node, group.Name + " at its declared level, overflowed to " + over.Name, nil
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
// placeForLoader lives with. A position that does not read is not offered, and is
// the error when none is.
func (d *Dispatcher) storeIntoLoader(home *loaders.Home, bin *bins.Bin) (*nodes.Node, string, error) {
	l, err := d.db.GetLoader(home.LoaderID)
	switch {
	case plan.ReadFailed(err):
		return nil, "its loader could not be read", err
	case err != nil || l == nil || l.ArchivedAt != nil:
		return nil, "its loader is archived", nil
	}
	members, err := d.db.ListLoaderHomes(l.ID)
	if err != nil {
		return nil, "its loader's positions could not be read", err
	}
	// Whether a position takes this carrier is the one carrier question
	// (binresolver.CarrierAllowedAt) of the position's Allowed Bin Types, the
	// window's one carrier list. A list that cannot be read takes nothing.
	reads := &binresolver.FenceReads{DB: d.db}
	var unread error
	takes := func(m loaders.Home) bool {
		ok, err := binresolver.CarrierAllowedAt(reads, m.PositionNodeID, bin.BinTypeID)
		if err != nil {
			log.Printf("dispatch: home of %s: node %d's carrier list unreadable (%v); not offered",
				bin.Label, m.PositionNodeID, err)
			unread = cmp.Or(unread, err)
			return false
		}
		return ok
	}
	free := func(m loaders.Home) *nodes.Node {
		n, nerr := d.db.GetNode(m.PositionNodeID)
		if nerr != nil || n == nil || !n.Enabled || !takes(m) {
			unread = cmp.Or(unread, readFailure(nerr))
			return nil
		}
		if blocked, block := CheckDropoffCapacityForType(d.db, n.Name, 0, binresolver.KnownCarrier(bin)); blocked {
			unread = cmp.Or(unread, block.Err)
			return nil
		}
		return n
	}
	for _, m := range members {
		if m.Kind != loaders.HomeKindBuffer && (m.PayloadCode == "" || m.PayloadCode == bin.PayloadCode) {
			if n := free(m); n != nil {
				return n, "", nil
			}
		}
	}
	for _, m := range members {
		if m.Kind == loaders.HomeKindBuffer {
			if n := free(m); n != nil {
				return n, "", nil
			}
		}
	}
	return nil, fmt.Sprintf("loader %s has no free home or buffer for it", l.Name), unread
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
