package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// orderPlacesBinAtAny reports whether a live order will place a bin at any of
// the given nodes: the destination question the changeover start gates, a line's
// REQUEST (binComing) and a landing's stranger test (strangerBy) ask, answered by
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
// name: the seat, the carrier's part, the counter's drain answer and the pull
// bit, all from the node's one runtime row, and what Core's record shows there. It
// is the one reader behind the changeover planner's passes (the carrier rule,
// the reuse shortcut, applyAlreadyDone, rule 12) and its running side (pullsOf):
// the process and its nodes are read once, and each node's row at most once,
// however many passes ask. A node the process does not own answers the zero
// NodeState: seat, part, drain and type unknown.
func (e *Engine) nodeStateAt(processID int64) func(coreNode string) NodeState {
	process, _ := e.db.GetProcess(processID)
	wired := counterWired(process)
	nodes, err := e.db.ListProcessNodesByProcess(processID)
	if err != nil {
		return func(string) NodeState { return NodeState{} }
	}
	read := map[string]NodeState{}
	var record map[string]binAnswer           // Core's bins record of the process's nodes, read once on first ask
	var shown map[string]protocol.NodeBinsRow // the rows of that record that show a bin
	return func(coreNode string) NodeState {
		if st, ok := read[coreNode]; ok {
			return st
		}
		if record == nil {
			record, shown = e.processRecord(nodes)
		}
		var st NodeState
		if node := findNodeByCoreName(nodes, coreNode); node != nil {
			// A row that cannot be read is unsure: the zero NodeState.
			rt, err := e.db.GetProcessNodeRuntime(node.ID)
			if err == nil || errors.Is(err, sql.ErrNoRows) {
				st = nodeStateOf(rt, wired)
				st.Empty, st.BinType = record[coreNode] == binNone, shown[coreNode].BinTypeCode
				st.Shown = rt != nil && rt.ActiveBinID != nil && shown[coreNode].BinID == *rt.ActiveBinID
			}
		}
		read[coreNode] = st
		return st
	}
}

// nodeStateOf is what the Edge's own runtime row says of a node: the seat, the
// part, the drain and the pull bit. rt nil is a node with no runtime row: none
// of them.
func nodeStateOf(rt *processes.RuntimeState, wired bool) NodeState {
	var st NodeState
	if rt == nil {
		return st
	}
	st.Part, st.PartKnown, st.Drain = string(rt.LinesidePayloadCode), rt.LinesidePayloadKnown, drainOf(rt, wired)
	st.Pulls = rt.ActivePull
	switch {
	case rt.ActiveBinID != nil:
		st.Seat = SeatBin
	case carrierGone(rt):
		st.Seat = SeatEmpty
	}
	return st
}

// binAnswer is what the Edge's copy of Core's record says of a node: a bin,
// none, or that it cannot answer (the zero value).
type binAnswer int

const (
	// binUnanswered: a copy that may not be decided from, a name it holds no row
	// for, or a name Core's node list does not know. Core is never unsure of its
	// own record; the Edge's copy is. Read as a bin: only binNone is empty.
	binUnanswered binAnswer = iota
	binThere
	binNone
)

// coreRecordAt is Core's bins record at one name: a bin or none when the row
// answers the place occupied or empty, else it cannot answer.
func coreRecordAt(rows map[string]protocol.NodeBinsRow, name string) binAnswer {
	switch r, ok := rows[name]; {
	case !ok || (r.State != protocol.BinsStateEmpty && r.State != protocol.BinsStateOccupied):
		return binUnanswered
	case r.Occupied:
		return binThere
	}
	return binNone
}

// recordKnownNodesOnly takes back an "empty" read at a name Core's node list
// does not know: Core answers such a name as present and unoccupied, so a
// mistyped position would read empty at every START. An empty list (a fresh
// Edge, a restart) is no evidence that a name is wrong, and checks nothing.
// PIN: TestRecordKnownNodesOnly_ReadsTheListHeld
func (e *Engine) recordKnownNodesOnly(record map[string]binAnswer) map[string]binAnswer {
	known, held := e.knownCoreNames()
	if held == 0 {
		log.Printf("[occupied-check] Core's node list has not come, so the changeover's nodes are not checked against it")
		return record
	}
	out := make(map[string]binAnswer, len(record))
	for name, a := range record {
		if a == binNone && !known[name] {
			log.Printf("[occupied-check] %q is not a node Core knows (%d known): its empty reading is not used. "+
				"Check the spelling against the node picker, or sync nodes if Core has just been reconfigured.", name, held)
			a = binUnanswered
		}
		out[name] = a
	}
	return out
}

// processRecord is Core's bins record of a process's nodes
// (recordKnownNodesOnly): one read of the Edge's in-memory copy
// (binsForDecision), no query and no round trip. With it, the rows that show a
// bin.
func (e *Engine) processRecord(nodes []processes.Node) (map[string]binAnswer, map[string]protocol.NodeBinsRow) {
	rec, shown := map[string]binAnswer{}, map[string]protocol.NodeBinsRow{}
	names := make([]string, 0, len(nodes))
	for i := range nodes {
		names = append(names, nodes[i].CoreNodeName)
		rec[nodes[i].CoreNodeName] = binUnanswered
	}
	rows, err := e.binsForDecision(names...)
	if err != nil {
		return rec, shown
	}
	for _, n := range names {
		rec[n] = coreRecordAt(rows, n)
		if rec[n] == binThere {
			shown[n] = rows[n]
		}
	}
	return e.recordKnownNodesOnly(rec), shown
}

// storedStepsOf is a stored order's steps.
func (e *Engine) storedStepsOf(orderID int64) ([]protocol.ComplexOrderStep, error) {
	raw, err := e.db.GetOrderStepsJSON(orderID)
	if err != nil {
		return nil, err
	}
	return decodeSteps(raw)
}
