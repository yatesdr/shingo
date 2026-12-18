package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/release"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// orderPlacesBinAtAny reports whether a live order will place a bin at any of
// the given nodes: the destination question the changeover start gates and a
// landing's stranger test (strangerBy) ask, answered by
// protocol.OrderPlacesBinAt, the one rule both modules read (a complex order by
// its steps, any other by its delivery node; the orders table's delivery_node
// comment in shingo-edge/store/schema/baseline.sql says which column answers
// which shape). A plain order's steps are not read. It fails closed where a
// complex order's shape cannot be established (an unreadable row, steps never
// stored, undecodable steps): that cannot prove the leg irrelevant, unlike a
// plain order, which stores no steps.
func (e *Engine) orderPlacesBinAtAny(o *orders.Order, nodes []string) bool {
	var steps []protocol.ComplexOrderStep
	if o.OrderType == protocol.OrderTypeComplex {
		var err error
		if steps, err = e.storedStepsOf(o.ID); err != nil {
			return true // cannot read or decode the plan — cannot prove it is irrelevant
		}
	}
	for _, n := range nodes {
		if protocol.OrderPlacesBinAt(o.OrderType, steps, o.DeliveryNode, n) {
			return true
		}
	}
	return false
}

// orderRefillsNodeItself reports whether this order's own plan already brings
// coreNode its replacement carrier, which ensureSequentialBackfill asks before
// minting a second one. It is a property of the order's steps, not its origin
// (a sequential Order A is complex, so its steps answer); the two Order A
// shapes come from two builders and differ in exactly this:
//
//	BuildSequentialRemovalSteps        wait(N) pickup(N) dropoff(OUT)
//	  removes only — the position gets nothing back, so a backfill is the
//	  only thing that will feed it. false.
//	buildSequentialPerPositionSwap     wait(N) pickup(N) dropoff(OUT)
//	                                     pickup(IN) dropoff(N)
//	  a round trip — it fetches the new style's carrier and sets it down on
//	  the same position. true, and a backfill would be a SECOND carrier for
//	  one slot. (A tool change's trip, toolChangeTrip, has the same
//	  tail and is covered by the same read.)
//
// Asking the shape rather than "is a changeover running" keeps the two answers
// from drifting: a builder that starts or stops refilling its own node changes
// this predicate's answer in the same change as the plan.
// PIN: TestSequentialChangeover_OnePositionGetsOneCarrier, TestSequentialSteadyState_RemovalStillMintsTheBackfill
func (e *Engine) orderRefillsNodeItself(order *orders.Order, coreNode string) bool {
	if order == nil || coreNode == "" {
		return false
	}
	return e.orderPlacesBinAtAny(order, []string{coreNode})
}

func decodeSteps(stepsJSON string) ([]protocol.ComplexOrderStep, error) {
	if stepsJSON == "" {
		return nil, fmt.Errorf("no steps stored")
	}
	var steps []protocol.ComplexOrderStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		return nil, fmt.Errorf("decode steps: %w", err)
	}
	return steps, nil
}

// liftAhead is where a live order stands against the next lift its steps make
// at one of a set of nodes.
type liftAhead int

const (
	// liftNone: no lift at those nodes is still ahead of it.
	liftNone liftAhead = iota
	// liftHeld: a lift is ahead and the order is not yet released towards it;
	// the bin is still on the node and no robot is going for it.
	liftHeld
	// liftLeaving: the order is released towards the lift and the node still
	// holds a bin (binAt); the bin is leaving.
	liftLeaving
)

// orderLiftAheadAt reports whether a live order still has a lift ahead of it
// at one of nodes, and at which. It is read from the order's steps and where it
// stands in them, never from the mode that built it:
//
//   - its steps: a complex order's own; a simple order's are the one pickup at
//     its source and the set-down at its delivery node;
//   - its release point: a lift behind k station waits is released once the
//     order has been released past the k-th. A lift with no station wait before
//     it has nothing to hold it once the order is with the fleet, and an order
//     not yet with the fleet has no robot going for anything;
//   - once released, whether a bin is on the node (binAt): the one answer
//     (binOnNode), the planner's and REQUEST's, never the seat, which says
//     empty from the operator's produce RELEASE, before the robot lifts. A
//     node that still holds a bin, or that the answer is unsure of, is a lift
//     still ahead; one it reads empty is a lift behind the order.
//
// Before the release no lift can have happened, so the node is not asked. An
// unreadable row answers liftNone. The placing question (orderPlacesBinAtAny)
// fails closed on the same row, so the start gate still sees it.
func (e *Engine) orderLiftAheadAt(o *orders.Order, nodes []string, bin func(coreNode string) bool) (liftAhead, string) {
	steps, ok := e.orderSteps(o)
	if !ok {
		return liftNone, ""
	}
	waits := 0
	for _, s := range steps {
		if s.Action == protocol.ActionWait && protocol.IsStationWaitKind(s.WaitKind) {
			waits++
			continue
		}
		if s.Action != protocol.ActionPickup || !slices.Contains(nodes, s.Node) {
			continue
		}
		switch {
		case protocol.ChangeoverStartActionFor(o.Status) == protocol.ChangeoverStartCancel:
			return liftHeld, s.Node
		case waits > 0 && releasedWaits(o) < waits:
			return liftHeld, s.Node
		case bin(s.Node):
			return liftLeaving, s.Node
		}
	}
	return liftNone, ""
}

// orderSteps is an order's steps; a simple order's are its one pickup at its
// source and set-down at its delivery node. ok=false for a row that cannot be
// read, and for a simple order with no source.
func (e *Engine) orderSteps(o *orders.Order) ([]protocol.ComplexOrderStep, bool) {
	stepsJSON, err := e.db.GetOrderStepsJSON(o.ID)
	if err != nil {
		return nil, false
	}
	if stepsJSON == "" {
		if o.SourceNode == "" || o.SourceNode == o.DeliveryNode {
			return nil, false
		}
		return []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: o.SourceNode},
			{Action: protocol.ActionDropoff, Node: o.DeliveryNode},
		}, true
	}
	steps, err := decodeSteps(stepsJSON)
	return steps, err == nil
}

// releasedWaits is how many of the order's station waits it has been released
// past: those before the one it is staged at or heading to (release.PointOf,
// which counts the one it stands at once its release has gone out:
// release.ReleasedFromWait).
func releasedWaits(o *orders.Order) int {
	intent, err := release.DecodeIntent(o.ReleaseIntent)
	if err != nil {
		intent = nil
	}
	return release.PointOf(o.Status, o.StationWait, o.WaitKind, intent, nil).Ordinal
}

// Seat is what a process node's seat says stands on it.
type Seat int

const (
	// SeatUnknown: the seat cannot say. Its carrier was never bound (placed
	// by a path that sent no landing), or the row cannot be read.
	SeatUnknown Seat = iota
	// SeatBin: a bin is bound to the seat.
	SeatBin
	// SeatEmpty: no bin is bound and the last carrier is recorded as gone
	// (carrierLeft writes the departure with the pointer).
	SeatEmpty
)

// nodeStateAt reads what stands on each of a process's nodes, by core node
// name: the seat, the carrier's part and the counter's drain answer, all from
// the node's one runtime row, and the bin's type from Core's record. It is the
// one reader behind the changeover planner's passes (the carrier rule, the
// reuse shortcut's drain, ApplyNodeState, the old carrier's aim) and the start
// gate's read (binAt): the process and its nodes are read once, and each
// node's row at most once, however many passes ask. A node the process does
// not own answers the zero NodeState: seat, part, drain and type unknown.
func (e *Engine) nodeStateAt(processID int64) func(coreNode string) NodeState {
	process, _ := e.db.GetProcess(processID)
	wired := counterWired(process)
	nodes, err := e.db.ListProcessNodesByProcess(processID)
	if err != nil {
		return func(string) NodeState { return NodeState{} }
	}
	read := map[string]NodeState{}
	var record map[string]binAnswer // Core's bins record of the process's nodes, read once on first ask
	var types map[string]string     // the bin type that record names at each node it reads a bin on
	return func(coreNode string) NodeState {
		if st, ok := read[coreNode]; ok {
			return st
		}
		if record == nil {
			record, types = e.processRecord(nodes)
		}
		var st NodeState
		if node := findNodeByCoreName(nodes, coreNode); node != nil {
			// A node with no runtime row has recorded no landing: Core's record
			// answers. A row that cannot be read is unsure: the zero NodeState.
			rt, err := e.db.GetProcessNodeRuntime(node.ID)
			if err == nil || errors.Is(err, sql.ErrNoRows) {
				st = nodeStateOf(rt, wired, record, coreNode, clock.Now())
			}
			if st.answer() == binThere {
				st.BinType = types[coreNode]
			}
		}
		read[coreNode] = st
		return st
	}
}

// nodeStateOf is what nodeStateAt reads at one process node: Empty and
// Answered are the one answer (binOnNode, over Core's record and the node's
// runtime row), and the seat, the part and the drain are the Edge's own, from
// the row. rt nil is a node with no runtime row: no landing, no seat, no part,
// no drain.
func nodeStateOf(rt *processes.RuntimeState, wired bool, record map[string]binAnswer, coreNode string, now time.Time) NodeState {
	a := binOnNode(record, coreNode, rt, now)
	st := NodeState{Empty: a == binNone, Answered: a != binUnanswered}
	if rt == nil {
		return st
	}
	st.Part, st.PartKnown, st.Drain = string(rt.LinesidePayloadCode), rt.LinesidePayloadKnown, drainOf(rt, wired)
	switch {
	case rt.ActiveBinID != nil:
		st.Seat = SeatBin
	case carrierGone(rt):
		st.Seat = SeatEmpty
	}
	return st
}

// processRecord is Core's bins record of a process's nodes as REQUEST reads
// one cell's (claimOccupancy, recordKnownNodesOnly): one read of the Edge's
// in-memory copy (binsForDecision), no query and no round trip; a name the
// copy holds no row for, a copy that may not be decided from, and a name
// Core's node list does not know each cannot answer (coreRecordAt). With it,
// the bin type the same rows name at each node they read a bin on.
func (e *Engine) processRecord(nodes []processes.Node) (map[string]binAnswer, map[string]string) {
	rec, types := map[string]binAnswer{}, map[string]string{}
	names := make([]string, 0, len(nodes))
	for i := range nodes {
		names = append(names, nodes[i].CoreNodeName)
		rec[nodes[i].CoreNodeName] = binUnanswered
	}
	rows, err := e.binsForDecision(names...)
	if err != nil {
		return rec, types
	}
	for _, n := range names {
		rec[n], _ = coreRecordAt(rows, n)
		if rec[n] == binThere {
			types[n] = rows[n].BinTypeCode
		}
	}
	return e.recordKnownNodesOnly(rec, "the changeover's nodes"), types
}

// binAt is nodeStateAt's one answer to "is there a bin on this node"
// (binOnNode; NodeState.Empty is its negation) alone, for the start gate
// (orderLiftAheadAt), which asks only that.
func (e *Engine) binAt(processID int64) func(coreNode string) bool {
	state := e.nodeStateAt(processID)
	return func(coreNode string) bool { return state(coreNode).answer().bin() }
}

// storedStepsOf is a stored order's steps.
func (e *Engine) storedStepsOf(orderID int64) ([]protocol.ComplexOrderStep, error) {
	raw, err := e.db.GetOrderStepsJSON(orderID)
	if err != nil {
		return nil, err
	}
	return decodeSteps(raw)
}
