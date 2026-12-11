package dispatch

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"

	"shingocore/store/reservations"
)

// The mutual dig hold reported as itself: in a dig-vs-dig standoff every wait
// is recorded correctly and individually, and nothing says the digs hold each
// other, so the sweep finds the loop and records one finding. It only alarms; a
// human rules each incident. The automatic retreat (a dig putting its blocker
// back at its own lane's mouth) is ruled out, and bindChosenDestination asserts
// against it. Its normal state is finding nothing: a firing means the plan-time
// capacity check mis-counted or something it does not see ate the room.
// docs/lanes.md, "The standoff tripwire".

// standoffAction is the recovery-action name a mutual dig hold is filed under.
const standoffAction = "dig_standoff_detected"

// SweepMutualDigHolds walks holder-of-holder across the running digs and records
// every closed walk it finds. Returns the number of distinct standoffs recorded,
// which is zero on a healthy plant and is the number a soak reads.
func (d *Dispatcher) SweepMutualDigHolds() int {
	if d.laneLock == nil {
		return 0
	}
	edges, lanes := d.digBlockingEdges()
	if len(edges) == 0 {
		return 0
	}
	recorded := 0
	for _, cycle := range closedWalks(edges) {
		d.recordStandoff(cycle, lanes)
		recorded++
	}
	return recorded
}

// digBlockingEdges builds the holder-of-holder graph: an edge from each dig
// that still owes a blocker a slot to the dig whose lane holds the parking it
// wanted. The edge is re-derived from state through the predicate that made
// the wait (findShuffleSlots with the dig's asker, whose DigParkingHeldError
// carries the holder's id), not parsed from queue_reason prose. A dig with no
// outstanding claim has no edge.
func (d *Dispatcher) digBlockingEdges() (map[int64]int64, map[int64]string) {
	holds, err := reservations.ListDigHolds(d.db.DB)
	if err != nil {
		log.Printf("dig standoff: could not read the dig holds: %v (skipping this pass)", err)
		return nil, nil
	}
	edges := map[int64]int64{}
	lanes := map[int64]string{}
	for _, h := range holds {
		if _, done := edges[h.OrderID]; done {
			continue // one edge per dig; the first lane that answers is enough
		}
		lane, lErr := d.db.GetNode(h.LaneID)
		if lErr != nil || lane == nil || lane.ParentID == nil {
			continue
		}
		// Does this dig still owe a blocker a slot? Asked through the same
		// predicate admission counts with, so the tripwire and the claim cannot
		// disagree about what "owing" means.
		owing, oErr := d.db.ListOutstandingDigClaims(*lane.ParentID, reservations.Anyone)
		if oErr != nil {
			continue
		}
		if !slices.Contains(owing, h.OrderID) {
			continue
		}
		_, sErr := findShuffleSlots(d.db, h.LaneID, *lane.ParentID, 1, d.digAsker(h.OrderID), noClaimantYet, nil)
		var held *DigParkingHeldError
		if !errors.As(sErr, &held) || held.HolderID == 0 {
			continue // not blocked by another dig: no edge
		}
		edges[h.OrderID] = held.HolderID
		lanes[h.OrderID] = lane.Name
	}
	return edges, lanes
}

// closedWalks returns every distinct cycle in a graph where each node has at
// most one outgoing edge (each dig waits on one holder): a walk per node, and
// a revisit inside the current walk is the cycle. Cycles are canonicalised by
// their smallest order id and de-duplicated, so a three-way standoff is
// reported once.
func closedWalks(edges map[int64]int64) [][]int64 {
	var out [][]int64
	seen := map[string]bool{}
	for start := range edges {
		pos := map[int64]int{}
		var path []int64
		for at, ok := start, true; ok; at, ok = edges[at] {
			if i, dup := pos[at]; dup {
				cycle := canonicalCycle(path[i:])
				key := fmt.Sprint(cycle)
				if !seen[key] {
					seen[key] = true
					out = append(out, cycle)
				}
				break
			}
			pos[at] = len(path)
			path = append(path, at)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

// canonicalCycle rotates a cycle to start at its smallest id so the same standoff
// found from three different entry points produces one key.
func canonicalCycle(cycle []int64) []int64 {
	if len(cycle) == 0 {
		return cycle
	}
	min := 0
	for i, v := range cycle {
		if v < cycle[min] {
			min = i
		}
	}
	out := make([]int64, 0, len(cycle))
	out = append(out, cycle[min:]...)
	out = append(out, cycle[:min]...)
	return out
}

// recordStandoff files one closed walk as its own defect row and says it loudly.
//
// LOUD IS THE POINT. A standoff is a set of loaded robots that will not move
// again without intervention, and the individual waits under it all look lawful —
// each one names a real lane held by a real dig with a real releaser. Reporting it
// at the volume of an ordinary wait would bury the one line that says the waits
// are circular.
func (d *Dispatcher) recordStandoff(cycle []int64, lanes map[int64]string) {
	var parts []string
	for _, id := range cycle {
		if lane := lanes[id]; lane != "" {
			parts = append(parts, fmt.Sprintf("dig %d (digging %s)", id, lane))
		} else {
			parts = append(parts, fmt.Sprintf("dig %d", id))
		}
	}
	loop := strings.Join(parts, " waits on ")
	detail := fmt.Sprintf("MUTUAL DIG HOLD, %d digs: %s waits on dig %d — the walk is closed. "+
		"Every one of these waits is individually lawful and none of them can clear: each dig is "+
		"holding the lane the next one needs for parking, and each is waiting for a slot only "+
		"another member of the cycle can release. It will not self-clear. "+
		"There is no dig admission ledger counting a group's usable room (§R.79 deleted it): the "+
		"plan-time count asks only whether the dig's own blockers have somewhere to go now, it "+
		"reads the shuffle pool, and the pool does not read the slot reservation book the claim "+
		"refuses on — so several digs can each be satisfied by the same slot, and a plan's room "+
		"can be eaten by a writer no count sees. A human rules the incident; nothing automatic runs.",
		len(cycle), loop, cycle[0])

	if err := d.db.RecordRecoveryAction(standoffAction, "order", cycle[0], detail, "system"); err != nil {
		log.Printf("dig standoff: could not record the standoff for dig %d: %v", cycle[0], err)
	}
	log.Printf("DIG STANDOFF: %s", detail)
}
