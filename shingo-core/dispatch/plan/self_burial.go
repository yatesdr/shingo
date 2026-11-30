package plan

import (
	"fmt"

	"shingo/protocol"

	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/store/nodes"
)

// OwnPickupLane is the lane in which a drop at dropNode would stand in front of
// a pickup this same plan makes later there, or 0. laterPickups are the plan's
// pickups after the drop, as named now (a group or unknown node is skipped);
// same lane means the same LANE parent at a strictly greater depth, and tiers
// directly under a group are not asked. The slot selector cannot see plan
// order (its burial clause exempts the asker), so the plan asks: intake and
// replay step resolution, as unwallOwnPickups's trigger; the gate's release
// asks ChooseDrop with the later pickups set aside from the start.
// PIN: TestC2bPin_ASwapNeverDropsInFrontOfItsOwnPickup (dispatch)
func (p *Planner) OwnPickupLane(dropNode string, laterPickups []string) int64 {
	return p.ownPickupLaneOver(p.db, dropNode, laterPickups)
}

// ownPickupLaneOver is OwnPickupLane with the drop and the later pickups read by name
// through r: the store, or the replay walk's one read of its steps (walkNodes).
// The lane itself is the store's read by id.
func (p *Planner) ownPickupLaneOver(r stepReader, dropNode string, laterPickups []string) int64 {
	drop, err := r.GetNodeByDotName(dropNode)
	if err != nil || drop == nil || drop.ParentID == nil || drop.Depth == nil {
		return 0
	}
	for _, name := range laterPickups {
		pk, err := r.GetNodeByDotName(name)
		if err != nil || pk == nil || pk.ParentID == nil || pk.Depth == nil || *pk.ParentID != *drop.ParentID {
			continue
		}
		if *pk.Depth <= *drop.Depth {
			continue
		}
		lane, err := p.db.GetNode(*drop.ParentID)
		if err == nil && lane != nil && lane.NodeTypeCode == protocol.NodeClassLANE {
			return lane.ID
		}
		return 0
	}
	return 0
}

// LaterPickups is the nodes of the pickups after step i of a resolved plan.
func LaterPickups(steps []Step, i int) []string {
	var out []string
	for j := i + 1; j < len(steps); j++ {
		if steps[j].Action == protocol.ActionPickup && steps[j].Node != "" {
			out = append(out, steps[j].Node)
		}
	}
	return out
}

// groupDrop is a group drop a resolution walk chose, held for unwallOwnPickups until
// every step of the plan has its slot (unwallOwnPickups). i indexes the resolved
// plan; payload and stated are what the drop was resolved with, for the re-ask.
type groupDrop struct {
	i       int
	group   string
	payload string
	stated  binresolver.BinTypeStatement
}

// unwallOwnPickups re-asks, on the fully resolved plan, a group drop that stands
// in front of a pickup this plan makes later in the same lane: the chooser is
// asked again with the lanes of every later pickup set aside
// (DropNeed.LaterPickups, ChooseDrop's hard rule S), in place, so the answer
// walls no second later pickup either. It runs after the walk because the walk
// resolves left to right, and a later pickup may still name its group when the
// drop is resolved. It reports whether any step moved; a group with nowhere
// else is the resolver's capacity error. r reads by name: the store at intake,
// the replay walk's one read of its steps on replay.
// PIN: TestC2bPin_ADropNeverWallsAGroupPickupResolvedAfterIt (dispatch)
func (p *Planner) unwallOwnPickups(r stepReader, steps []Step, drops []groupDrop, asker domain.DigAsker) (bool, error) {
	moved := false
	for _, gd := range drops {
		later := LaterPickups(steps, gd.i)
		lane := p.ownPickupLaneOver(r, steps[gd.i].Node, later)
		if lane == 0 {
			continue
		}
		g, err := r.GetNodeByDotName(gd.group)
		if err != nil || g == nil {
			return moved, fmt.Errorf("step %d: cannot resolve group %s: %v", gd.i, gd.group, err)
		}
		choice, err := p.ChooseDrop(g, DropNeed{Payload: gd.payload, Stated: gd.stated, Asker: asker, LaterPickups: later})
		if err != nil {
			return moved, fmt.Errorf("step %d: cannot resolve group %s: %w", gd.i, gd.group, err)
		}
		p.debug("plan: a drop into %s would wall this plan's own later pickup in lane %d — re-asked without the "+
			"lanes of its later pickups: %s", gd.group, lane, choice.Slot.Name)
		if choice.Slot.Name != steps[gd.i].Node {
			steps[gd.i].Node = choice.Slot.Name
			moved = true
		}
	}
	return moved, nil
}

// laneExcludingResolver is the resolver's store arm with lanes set aside
// (binresolver.DefaultResolver.ResolveStoreExcludingLanes).
type laneExcludingResolver interface {
	ResolveStoreExcludingLanes(group *nodes.Node, payloadCode string, stated binresolver.BinTypeStatement,
		asker domain.DigAsker, exclude map[int64]bool) (*binresolver.ResolveResult, error)
}
