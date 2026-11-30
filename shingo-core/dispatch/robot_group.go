package dispatch

// The capability decision: which robots may carry this order. A payload's
// robot group may relax for empty and near-empty bins, so a smaller robot
// answers a pickup that only needs the big ones when full. Shingo has no weight
// model: the engineer configuring the payload supplies the threshold, in
// units. The count is Core's (bins.uop_remaining), never the Edge's cached
// one: a counter that is not wired leaves Core's count at the loaded value,
// which reads full and only fails to relax, while the Edge's reads empty, which
// would put a small robot under a full bin.

import (
	"fmt"
	"log"

	"shingocore/store/bins"
	"shingocore/store/orders"
)

// rule names which branch decided a robot group. It exists so the dispatch log
// records the REASON and not just the answer: "strict" is the verdict of four
// different branches, and a wrong-robot report that cannot tell them apart
// cannot be chased. Stringer rather than a bare int so renumbering the
// constants cannot silently change what an old log line meant.
type rule int

const (
	// ruleNoPayload: a bare carrier. ClearForReuse blanks payload_code, so an
	// emptied bin has no template to read and no count worth reading. It is
	// empty by definition, and the only thing that can hold it back is its
	// carrier type — which is exactly what an empty FG rack needs.
	ruleNoPayload rule = iota + 1
	// ruleEmpty: a payload-bearing bin the count says is drained.
	ruleEmpty
	// ruleNegativeCount: the count went below zero. Treated as drained, see
	// the comment on decideRobotGroup. Kept apart from ruleEmpty so the log
	// still says the count was negative.
	ruleNegativeCount
	// ruleNoCapacity: the payload template carries no capacity, so there is no
	// denominator and no fraction to compare. A config gap, not a bin state.
	ruleNoCapacity
	// ruleNearEmpty: at or below the configured fraction of capacity.
	ruleNearEmpty
	// ruleAboveThreshold: everything else. NOT "full" — a bin at 80% is here
	// too, and naming it full would invite someone to read the log as a
	// statement about the bin rather than about the threshold.
	ruleAboveThreshold
)

func (r rule) String() string {
	switch r {
	case ruleNoPayload:
		return "no_payload"
	case ruleEmpty:
		return "empty"
	case ruleNegativeCount:
		return "negative_count"
	case ruleNoCapacity:
		return "no_capacity"
	case ruleNearEmpty:
		return "near_empty"
	case ruleAboveThreshold:
		return "above_threshold"
	default:
		return fmt.Sprintf("rule(%d)", int(r))
	}
}

// groupFacts is every input to the capability decision: plain data from one
// joined bin read (store/bins.BinJoinQuery joins bin_types and payloads), so
// decideRobotGroup is a pure function tested by a table. The zero value returns
// the payload's own group, "" (the vendor default).
type groupFacts struct {
	requiredGroup  string // bin_types.required_robot_group — a refusal, see below
	payloadCode    string // bins.payload_code
	remaining      int    // bins.uop_remaining
	capacity       int    // payloads.uop_capacity
	payloadGroup   string // payloads.robot_group — the group for a loaded bin
	nearEmptyGroup string // payloads.near_empty_robot_group
	allowNearEmpty bool   // payloads.near_empty_enabled
	thresholdPct   int    // payloads.near_empty_threshold_pct
}

// decideRobotGroup answers which SEER robot group may carry this bin, and
// which branch said so. bin_types.required_robot_group replaces the relaxed
// outcome only, never a loaded bin's: a carrier can make the decision heavier,
// never lighter (a full rack goes to its payload's group, which already counts
// the rack). Robot groups are opaque strings, so "replaces" is the testable
// word, not "caps". A negative count (ticks against a bin not really being
// consumed) takes the relaxed outcome like zero, on its own branch so the log
// says so.
// PIN: TestDecideRobotGroup
func decideRobotGroup(f groupFacts) (string, rule) {
	// The relaxed outcome, decided once. A blank nearEmptyGroup under
	// allowNearEmpty means the vendor default, any robot: near_empty_enabled
	// is what tells "relax to anybody" from "not configured".
	relaxed := f.payloadGroup
	if f.allowNearEmpty {
		relaxed = f.nearEmptyGroup
	}
	if f.requiredGroup != "" {
		relaxed = f.requiredGroup
	}

	switch {
	case f.payloadCode == "":
		return relaxed, ruleNoPayload
	case f.remaining == 0:
		return relaxed, ruleEmpty
	case f.remaining < 0:
		return relaxed, ruleNegativeCount
	case f.capacity <= 0:
		return f.payloadGroup, ruleNoCapacity
	// CROSS-MULTIPLIED, NEVER DIVIDED. remaining/capacity in integers truncates
	// to 0 for every partially-drained bin (1000/2160 is 0), and 0 <= any
	// threshold, so the naive form relaxes the whole plant. In floats it
	// misreads the boundary operators will actually set. This form is exact,
	// cannot divide by zero, and the largest product in play is about 12000*100.
	case f.remaining*100 <= f.capacity*f.thresholdPct:
		return relaxed, ruleNearEmpty
	default:
		return f.payloadGroup, ruleAboveThreshold
	}
}

// robotGroupForOrder resolves the SEER robot-dispatch group for an order and
// logs which rule decided it: the one site the plain, complex and gated
// request builders share, so every create's decision is recorded. An
// unresolvable payload degrades to "" (any robot: a config read must not stall
// material flow); an unreadable bin degrades to the payload's own group (a
// failed read must not relax). It decides per cart the robot will lift
// (capabilityBins): a cart decided by its payload's own group is strict, and
// the order takes the first strict cart's group; two strict carts naming
// different groups is a configuration conflict, logged, never relaxed. With no
// strict cart, the first cart's relaxed group stands.
func (d *Dispatcher) robotGroupForOrder(order *orders.Order, carts []*bins.Bin) string {
	if len(carts) == 0 {
		// No cart to read. Fall back to the payload the ORDER names, which is
		// the pre-feature behaviour verbatim, and say bin=none so the verdict
		// is distinguishable from a real near-empty decision.
		group := d.robotGroupForPayload(order.PayloadCode)
		d.dbg("robot group: order=%d bin=none payload=%q group=%q (no bin resolved; payload group only)",
			order.ID, order.PayloadCode, group)
		return group
	}

	group, strict := "", false
	for i, bin := range carts {
		g, r := decideRobotGroup(cartGroupFacts(order, bin))
		d.dbg("robot group: order=%d bin=%s payload=%q remaining=%d/%d pct=%d rule=%s group=%q",
			order.ID, bin.Label, bin.PayloadCode, bin.UOPRemaining, bin.UOPCapacity,
			nearEmptyPct(bin.UOPRemaining, bin.UOPCapacity), r, g)
		// A payload-bearing bin reading below zero is still worth saying out loud:
		// the count is off even though dispatch treats the bin as empty.
		if r == ruleNegativeCount {
			log.Printf("dispatch: bin %s carries %s but reads %d units — negative count, treated as empty for robot group %q",
				bin.Label, bin.PayloadCode, bin.UOPRemaining, g)
		}
		cartStrict := r == ruleNoCapacity || r == ruleAboveThreshold
		switch {
		case i == 0:
			group, strict = g, cartStrict
		case cartStrict && !strict:
			group, strict = g, true
		case cartStrict && strict && g != group:
			log.Printf("dispatch: order %d lifts carts that need robot groups %q and %q — a configuration conflict; "+
				"it dispatches to %q, the first, and never to any robot", order.ID, group, g, group)
		}
	}
	return group
}

// cartGroupFacts is the group decision's inputs for one cart of the order. An
// order that asks for an empty is planned as one (SourcesEmpty): its cart's
// payload, and so its payload groups, do not decide.
func cartGroupFacts(order *orders.Order, bin *bins.Bin) groupFacts {
	facts := groupFacts{
		requiredGroup:  bin.CarrierRequiredRobotGroup,
		payloadCode:    bin.PayloadCode,
		remaining:      bin.UOPRemaining,
		capacity:       bin.UOPCapacity,
		payloadGroup:   bin.PayloadRobotGroup,
		nearEmptyGroup: bin.PayloadNearEmptyGroup,
		allowNearEmpty: bin.PayloadNearEmptyEnabled,
		thresholdPct:   bin.PayloadNearEmptyPct,
	}
	if SourcesEmpty(order.SourceIntent) {
		facts.payloadCode = ""
		facts.payloadGroup, facts.nearEmptyGroup = "", ""
		facts.allowNearEmpty, facts.thresholdPct = false, 0
	}
	return facts
}

// capabilityBins returns the order's carts, read fresh from its rows (one
// statement), or the bin the order means when none is on record
// (findFallbackBinAtSource). A create reads them once for the robot group
// (robotGroupForOrder) and the carrier keys (orderBlocks, createRun). A
// coordinated pair's evac leg has its line cart's rows written by the hand
// before the fleet create, so the read finds it.
// PIN: TestCarrierKeysWire_TheTwoRobotSwap
func (d *Dispatcher) capabilityBins(order *orders.Order) []*bins.Bin {
	carts, err := d.db.CartsOfOrder(order.ID)
	if err == nil && len(carts) > 0 {
		return carts
	}
	if err != nil {
		log.Printf("dispatch: order %d: read its carts for its robot group: %v — deciding on the bin it means", order.ID, err)
	}
	if bin, ok := d.findFallbackBinAtSource(order); ok {
		return []*bins.Bin{bin}
	}
	return nil
}

// nearEmptyPct is the fill percentage for the dispatch log. Reported separately
// from the decision so the log can show the number a human would check the
// threshold against, without the decision ever dividing. -1 when there is no
// denominator to divide by.
func nearEmptyPct(remaining, capacity int) int {
	if capacity <= 0 {
		return -1
	}
	return remaining * 100 / capacity
}
