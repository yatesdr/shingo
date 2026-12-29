package plan

import (
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/kanban"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// choose_drop.go: the one spelling of "choose a drop in this group": the hard
// rules first, then the group's configured store algorithm (binresolver's LKND
// and DPTH), no scoring. It is asked at plan time (intake, asker Anyone), at
// acquiring (the replay and asIntent's re-made choices) and at release (the
// group gate pass, which the valve at create runs), so the three agree.
// PIN: TestC2cPin_EveryDropInAGroupGoesThroughChooseDrop (dispatch)
//
//	enabled, payload and carrier allowed, empties-only, the declared level,
//	reachable, dig-free, the burial guard   the resolver's own fences
//	                                        (binresolver.ResolveStore), and the
//	                                        same ones of a slot offered as paper
//	                                        (StoreFitsPaper, PaperSlotsInGroup)
//	not in front of the order's own later   the lanes of every later pickup set
//	pickups                                 aside before the algorithm runs
//	a refused mouth is the next candidate   Refused, set aside the same way
//
// It writes nothing: a stranger's paper slot comes back with the take named,
// and the caller's store door takes it under lock (store.DB.ConfirmReleaseDrop,
// TakeGroupRoomByRank).

// ChooseDropDB is what the chooser reads beyond the resolver's store: the paper
// on a group's slots, and the demand an asker presents at a rank comparison.
type ChooseDropDB interface {
	PaperSlotsInGroup(groupID, owner int64) ([]nodes.PaperSlot, error)
	LoadDemandRank(orderID int64) (orders.DemandRank, error)
}

// DropNeed is what a drop asks the chooser with.
type DropNeed struct {
	// Payload is the drop's own payload (DropPayload): none for a carried
	// empty, which may be stored wherever an empty may stand.
	Payload string
	// Stated is the carrier the drop puts down: the carried bin's type at release,
	// BinTypeBeforeStep at acquiring.
	Stated binresolver.BinTypeStatement
	Asker  domain.DigAsker
	// LaterPickups are the nodes of the plan's pickups after this drop. The lane
	// each stands in is set aside before the algorithm runs, so a drop does not
	// stand in front of a pickup its own plan makes later (hard rule S).
	LaterPickups []string
	// Refused are the lanes whose admission refused this release: a refused
	// mouth is the next candidate, not a wait, while the group has one.
	Refused map[int64]bool
	// Lane narrows the ask to one lane: a drop with no group stamp (a
	// person-named slot stays lane-scoped) or a relay (not re-aimed). The same
	// chooser, asked a narrower question; nil asks the group.
	Lane *nodes.Node
	// Committed says the asker is a robot standing at the group's waiting spot,
	// dispatched and gate-staged. It may take an unsent plan's paper: paper
	// yields to a committed robot.
	Committed bool
	// Ranked asks for the group's whole order, not only its first answer: the
	// release walks it when a lane refuses, reading the group's slot state once
	// per release.
	Ranked bool
	// Loop carries the door's verdict that the cart is of the kanban's loop
	// (nodes.KanbanDoor.Loop): asked with direct, the store arm does not ask the level.
	Loop bool
	// Trade is the group pick's first rung for this drop, the swap on the cart's
	// own pinned home (binresolver.GroupResolver.Trade): set by the dispatch
	// pass's re-made choice, which has the order and its sibling
	// (ReComplexSteps), and asked on the ask with nothing set aside.
	Trade binresolver.TradeFunc
	// direct asks the group resolver's store arm itself rather than the general
	// resolver, which lists the group's children before delegating: the keeper's
	// and the cancel-return's ask (groupStore), whose group is an NGRP by its
	// config save and which does not pay that read. Unexported: this package's
	// group store sets it.
	direct bool
}

// DropChoice is the chooser's answer: the slot, the lane it stands in (0 for a
// flat child of the group), and — when the slot is a stranger's paper — the take.
type DropChoice struct {
	Slot   *nodes.Node
	LaneID int64
	Take   *PaperTake
	// Alternatives are the group's next answers, best first, for a Ranked ask:
	// one slot per other lane (its deepest usable) and each usable flat child.
	Alternatives []DropChoice
}

// PaperTake says the chosen slot is a stranger's groupRoom paper, and the right
// the asker takes it under: by commitment (a committed robot and an unsent
// holder) or, when that is false, by rank (the asker outranks the holder).
type PaperTake struct {
	ByCommitment bool
}

// Over is the planner reading through r instead of its own reader: the same
// parts over another view of the same store (a dispatch gate pass's memo of the
// group reads no release inside the pass can change). The default resolver is
// rebuilt over r, so the chooser's reads go through it too; any other resolver
// is kept as it is.
func (p *Planner) Over(r Reader) *Planner {
	q := *p
	q.db = r
	if _, ok := p.resolver.(*binresolver.DefaultResolver); ok || p.resolver == nil {
		q.resolver = &binresolver.DefaultResolver{DB: r, DebugLog: p.dbg}
	}
	return &q
}

// ChooseDrop chooses the slot a drop into group takes. The error is the
// resolver's when nothing is offered, so a caller's capacity classification
// (CapacityShape) reads it unchanged.
func (p *Planner) ChooseDrop(group *nodes.Node, need DropNeed) (DropChoice, error) {
	defer observe(p.db, "choose-drop")()
	resolver := p.resolver
	if resolver == nil {
		// A planner built without a group resolver (a test configuration;
		// NewPlanner is given one) still chooses through the resolver's own
		// rules, over the same reader, so the gate's release needs no injected
		// resolver for its own lane.
		resolver = &binresolver.DefaultResolver{DB: p.db, DebugLog: p.dbg}
	}
	if need.Lane != nil {
		res, err := resolver.Resolve(need.Lane, binresolver.ResolveModeStore, need.Payload, need.Stated, need.Asker, nil)
		if err != nil {
			return DropChoice{}, err
		}
		// HARD RULE S ON A LANE-SCOPED ASK. The selector exempts the asker and
		// cannot see plan order, so its slot may stand in front of a pickup this
		// plan makes later in the same lane. Asked of one lane, the
		// lane is then nowhere (OwnPickupLane is depth-aware, so a relay's own
		// node — a pickup at the drop's depth — does not refuse it).
		if p.OwnPickupLane(res.Node.Name, need.LaterPickups) == need.Lane.ID {
			return DropChoice{}, fmt.Errorf("no available slot in lane %s: every slot it offers order %d "+
				"walls the order's own later pickup there", need.Lane.Name, need.Asker.OrderID)
		}
		return DropChoice{Slot: res.Node, LaneID: need.Lane.ID}, nil
	}
	exclude := p.dropExclusions(need)
	if need.Ranked {
		if r, ok := resolver.(storeRanker); ok {
			ranked, rErr := r.RankStoreExcludingLanes(group, need.Payload, need.Stated, need.Asker, exclude)
			if rErr == nil && len(ranked) > 0 {
				choices := make([]DropChoice, 0, len(ranked))
				for _, n := range ranked {
					choices = append(choices, DropChoice{Slot: n, LaneID: laneOfChild(group, n)})
				}
				first := choices[0]
				first.Alternatives = choices[1:]
				return first, nil
			}
			if CapacityShape(rErr) != CapacitySlot || errors.Is(rErr, kanban.ErrAtLevel) {
				return DropChoice{}, rErr
			}
			if choice, ok := p.paperChoice(group, need, exclude); ok {
				return choice, nil
			}
			return DropChoice{}, rErr
		}
	}
	var (
		res *binresolver.ResolveResult
		err error
	)
	switch {
	case need.direct && len(exclude) == 0:
		gr := &binresolver.GroupResolver{DB: p.db, DebugLog: p.dbg, Loop: need.Loop}
		res, err = gr.ResolveStore(group, need.Payload, need.Stated, need.Asker)
	case len(exclude) == 0:
		// A drop with nothing to set aside asks the resolver's plain store arm
		// (the planner golden's group-resolver and doors cases are this path);
		// the dispatch pass's re-made choice asks it with the swap rung
		// (tradingResolver), which reads nothing more where no member is pinned
		// to a part.
		if tr, ok := resolver.(tradingResolver); ok && need.Trade != nil {
			res, err = tr.ResolveStoreTrading(group, need.Payload, need.Stated, need.Asker, need.Trade)
			break
		}
		res, err = resolver.Resolve(group, binresolver.ResolveModeStore, need.Payload, need.Stated, need.Asker, nil)
	default:
		r, ok := resolver.(laneExcludingResolver)
		if !ok {
			return DropChoice{}, fmt.Errorf("cannot resolve group %s without lanes %v: the resolver cannot set a lane aside",
				group.Name, exclude)
		}
		res, err = r.ResolveStoreExcludingLanes(group, need.Payload, need.Stated, need.Asker, exclude)
	}
	if err == nil {
		return DropChoice{Slot: res.Node, LaneID: laneOfChild(group, res.Node)}, nil
	}
	// A GROUP AT ITS LEVEL OFFERS NO PAPER: StoreFitsPaper asks the same level of a
	// paper slot and refuses it, so reading the paper could change no answer.
	if CapacityShape(err) != CapacitySlot || errors.Is(err, kanban.ErrAtLevel) {
		return DropChoice{}, err
	}
	if choice, ok := p.paperChoice(group, need, exclude); ok {
		return choice, nil
	}
	return DropChoice{}, err
}

// NoRoomFor asks the group pick for the set-down at step i of a plan whose own
// pass has not made it: nil when a member stands free for the cart, or the
// refusal is not one emptying a member answers; else the refusal, whose Takers
// are the members that would take the cart. The payload and the carrier are the
// ones that pass asks with (reResolveGroupStep), so the two agree. Reads only.
// PIN: TestSwapThroughBuffer_ChangeoverTakesTheBufferCart (dispatch)
func (p *Planner) NoRoomFor(group *nodes.Node, steps []Step, i int, orderPayload string,
	asker domain.DigAsker) *binresolver.NoRoomError {
	payload := DropPayload(i, steps[i].PayloadCode, orderPayload,
		func(j int) bool { return steps[j].Action == protocol.ActionPickup },
		func(j int) bool { return steps[j].Empty })
	_, err := p.ChooseDrop(group, DropNeed{Payload: payload, Asker: asker,
		Stated: cartStatement(p.CartBeforeStep(steps, i), orderPayload, payload)})
	var room *binresolver.NoRoomError
	if !errors.As(err, &room) {
		return nil
	}
	return room
}

// tradingResolver is the resolver's NGRP store arm with the swap rung asked
// (binresolver.DefaultResolver.ResolveStoreTrading).
type tradingResolver interface {
	ResolveStoreTrading(group *nodes.Node, payloadCode string, stated binresolver.BinTypeStatement,
		asker domain.DigAsker, trade binresolver.TradeFunc) (*binresolver.ResolveResult, error)
}

// storeRanker is the resolver's ranked store arm with lanes set aside
// (binresolver.DefaultResolver.RankStoreExcludingLanes).
type storeRanker interface {
	RankStoreExcludingLanes(group *nodes.Node, payloadCode string, stated binresolver.BinTypeStatement,
		asker domain.DigAsker, exclude map[int64]bool) ([]*nodes.Node, error)
}

// laneOfChild is the lane a chosen slot stands in, read off the node itself: a
// slot whose parent is the group is a flat child (0).
func laneOfChild(group, slot *nodes.Node) int64 {
	if slot == nil || slot.ParentID == nil || *slot.ParentID == group.ID {
		return 0
	}
	return *slot.ParentID
}

// dropExclusions is the set of lanes the algorithm must not offer: the lanes of
// the plan's later pickups, and the lanes that refused this release. A later
// pickup's lane is its node's parent; a parent that is not a lane of this group
// sets nothing aside, since no child of the group carries its id.
func (p *Planner) dropExclusions(need DropNeed) map[int64]bool {
	var out map[int64]bool
	add := func(id int64) {
		if out == nil {
			out = map[int64]bool{}
		}
		out[id] = true
	}
	for id, refused := range need.Refused {
		if refused {
			add(id)
		}
	}
	for _, name := range need.LaterPickups {
		n, err := p.db.GetNodeByDotName(name)
		if err != nil || n == nil || n.ParentID == nil || n.Depth == nil {
			continue
		}
		add(*n.ParentID)
	}
	return out
}

// paperChoice is the chooser's last resort: a lane slot free but for a
// stranger's groupRoom paper, offered only to an asker that may take it: taken
// by rank, or yielded to a committed robot.
//
//   - BY COMMITMENT: the asker is a robot at the group's spot and the holder
//     was never sent. No rank is asked: a plan does not block a committed robot.
//   - BY RANK: the asker outranks the holder (DemandRank.Outranks; a tie keeps
//     the incumbent).
//   - NOT a sent holder's paper, which is offered to nobody: commitment wins,
//     and a committed party taking a committed holder's paper by rank is not
//     built.
//
// A free slot is preferred over any take, since a take costs the holder a
// re-plan. Among takeable paper, the read's order (lanes in id order, deepest
// first) and the first slot the resolver's fences admit.
func (p *Planner) paperChoice(group *nodes.Node, need DropNeed, exclude map[int64]bool) (DropChoice, bool) {
	if need.Asker.OrderID == 0 {
		return DropChoice{}, false // intake: no row yet, so no rank and no commitment
	}
	paper, err := p.db.PaperSlotsInGroup(group.ID, need.Asker.OrderID)
	if err != nil {
		p.debug("plan: paper on %s unreadable (%v) — offering none", group.Name, err)
		return DropChoice{}, false
	}
	if len(paper) == 0 {
		return DropChoice{}, false
	}
	// DIG-FREE AND ENABLED, as the resolver asks it: a lane another order's dig
	// holds is not offered, nor a disabled one.
	children, err := p.db.ListChildNodesUnlocked(group.ID, need.Asker)
	if err != nil {
		return DropChoice{}, false
	}
	open := map[int64]*nodes.Node{}
	for _, c := range children {
		if c.Enabled {
			open[c.ID] = c
		}
	}
	var (
		rank     orders.DemandRank
		rankRead bool
	)
	gr := &binresolver.GroupResolver{DB: p.db, DebugLog: p.dbg}
	for _, ps := range paper {
		lane := open[ps.LaneID]
		if lane == nil || exclude[ps.LaneID] || ps.HolderSent {
			continue
		}
		take := &PaperTake{ByCommitment: need.Committed}
		if !need.Committed {
			if !rankRead {
				if rank, err = p.db.LoadDemandRank(need.Asker.OrderID); err != nil {
					return DropChoice{}, false
				}
				rankRead = true
			}
			holder := orders.DemandRank{Priority: ps.HolderPriority, CreatedAt: ps.HolderCreatedAt, ID: ps.HolderDemand}
			if !rank.Outranks(holder) {
				continue
			}
		}
		if !gr.StoreFitsPaper(group, lane, ps.Slot, need.Payload, need.Stated, need.Asker) {
			continue
		}
		p.debug("plan: %s has no free slot; order %d may take order %d's paper on %s (%s)", group.Name,
			need.Asker.OrderID, ps.Holder, ps.Slot.Name, map[bool]string{true: "a committed robot", false: "by rank"}[need.Committed])
		return DropChoice{Slot: ps.Slot, LaneID: ps.LaneID, Take: take}, true
	}
	return DropChoice{}, false
}
