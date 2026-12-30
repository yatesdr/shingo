package plan

import (
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/store/nodes"
)

// destination.go: the choice of destination, where a carrier bound for a group
// is put down. The choosing half only: the planner chooses, acquiring reserves.
// Every door that settles a group destination asks here (intake's first
// destination and its overflow, the scanner's dropoff settle and dug-lane
// re-aim, the plain-path move planner); the delivery_node write, the slot
// reservation, the release of the old one and the log line saying what the door
// did stay with the door.

// errNoResolver is what a planner built without a group resolver answers. Every
// caller guards on its own resolver first, so no production path should reach
// it.
var errNoResolver = errors.New("planner has no group resolver")

// StoreDestination chooses the child of a group (an NGRP, or a LANE) that a
// store puts its carrier on, with the carrier the caller could state: the
// answer of ChooseDrop, the one chooser every drop in a group goes through
// (PIN: TestC2cPin_EveryDropInAGroupGoesThroughChooseDrop), asked once.
//
// It is for a door that asks before it holds an order row (intake, the
// overflow, the move door) or may not write (the plain transport's decide).
// Asked for no order, the chooser offers no stranger's paper, so the answer is
// a free slot; a paper take reads as a full group here, and acquiring's settle
// (StoreDrop) makes it on the order's next pass.
func (p *Planner) StoreDestination(group *nodes.Node, payloadCode string, stated binresolver.BinTypeStatement,
	asker domain.DigAsker) (*binresolver.ResolveResult, error) {
	defer observe(p.db, "store-destination")()
	choice, err := p.StoreDrop(group, payloadCode, stated, asker)
	if err != nil {
		return nil, err
	}
	if choice.Take != nil {
		// Unreachable for the callers above (no order, no take). A caller that
		// could take paper and asked here would drop the take on the floor, so it
		// is told there is no free slot, in the capacity sentence callers read.
		return nil, fmt.Errorf("no available slot in node group %s", group.Name)
	}
	return &binresolver.ResolveResult{Node: choice.Slot}, nil
}

// StoreDrop is StoreDestination for a caller holding an order row (acquiring's
// settle and its dug-lane re-aim, the plain move's deferred group): the
// chooser's whole answer, so a slot that is a stranger's paper comes back with
// the take named (taken by rank), for the caller's store door to make.
func (p *Planner) StoreDrop(group *nodes.Node, payloadCode string, stated binresolver.BinTypeStatement,
	asker domain.DigAsker) (DropChoice, error) {
	if p.resolver == nil {
		return DropChoice{}, errNoResolver
	}
	return p.ChooseDrop(group, DropNeed{Payload: payloadCode, Stated: stated, Asker: asker})
}

// OverflowDestination chooses where a push goes when its group is at its level:
// the child the group's overflow destination would take, or false. One hop,
// not a chain: a group naming itself, an overflow that does not exist and an
// overflow with no room all answer false, and the push parks.
//
// The door (LifecycleService.tryOverflow) keeps the log line and the stamp.
//
// Only a plain group has one (nodes.OverflowGroupOf). The group's slot is chosen over one read
// of its children (overGroup).
func (p *Planner) OverflowDestination(group *nodes.Node, payloadCode string, stated binresolver.BinTypeStatement,
	asker domain.DigAsker) (string, bool) {
	defer observe(p.db, "overflow-destination")()
	dest, why, _ := nodes.OverflowGroupOf(p.db, group)
	if dest == nil {
		if why != "" {
			p.debug("intake: %s — parking instead", why)
		}
		return "", false
	}
	overflow := dest.Name
	// The overflow destination is the same placement one group over, so it gets
	// the same carrier answer rather than a second, weaker one.
	choice, err := p.overGroup(dest, nil).ChooseDrop(dest,
		DropNeed{Payload: payloadCode, Stated: stated, Asker: asker, direct: p.slotViews != nil && dest.NodeTypeCode == protocol.NodeClassNGRP})
	if err != nil || choice.Take != nil || choice.Slot == nil {
		p.debug("intake: overflow %s of %s has no room either (%v) — parking",
			overflow, group.Name, err)
		return "", false
	}
	return choice.Slot.Name, true
}

// KanbanSlot chooses the free slot of a kanban that one keeper
// ask fills: the group resolver's store mode, asked with the level's carrier
// type (the one door that has always named its carrier) and as nobody's dig.
//
// The group resolver directly, not StoreDestination: a kanban is an
// NGRP (its config save refuses anything else), so the child listing the
// general resolver makes before delegating would be a read the keeper never
// made. The resolver's per-child count + inflight >= 1 check is what bounds the
// keeper's loop, which is why the keeper births each ask before asking again.
func (p *Planner) KanbanSlot(group *nodes.Node, binTypeID int64) (*binresolver.ResolveResult, error) {
	defer observe(p.db, "kanban-slot")()
	return p.groupStore(group, "", binresolver.KnownBinType(binTypeID))
}

// GroupStoreSlot chooses the free child of a node group a carrier is stored in:
// the group resolver's store mode, asked with the carrier the caller states and
// as nobody's dig. The cancel-return's store into a claim's declared source
// asks it (dispatch StoreInto), and reads its refusal: a kanban at its
// level answers kanban.ErrAtLevel, which is what sends the bin
// one hop to the group's overflow.
func (p *Planner) GroupStoreSlot(group *nodes.Node, payloadCode string, stated binresolver.BinTypeStatement) (*binresolver.ResolveResult, error) {
	defer observe(p.db, "group-store-slot")()
	return p.groupStore(group, payloadCode, stated)
}

// groupStore is KanbanSlot's and GroupStoreSlot's one ask of the chooser
// (ChooseDrop), as nobody's dig and taking the
// group resolver's store arm directly (see KanbanSlot for why no child
// listing). Asked for no order, it is offered no paper; its refusal is the
// resolver's own, so kanban.ErrAtLevel still reads through.
func (p *Planner) groupStore(group *nodes.Node, payloadCode string, stated binresolver.BinTypeStatement) (*binresolver.ResolveResult, error) {
	choice, err := p.ChooseDrop(group, DropNeed{Payload: payloadCode, Stated: stated, Asker: domain.Anyone, direct: true})
	if err != nil {
		return nil, err
	}
	return &binresolver.ResolveResult{Node: choice.Slot}, nil
}
