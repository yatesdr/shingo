package plan

import (
	"cmp"
	"slices"

	"shingo/protocol"
)

// purposeSwap is the purpose of a normal swap's waits (the Edge's
// release.PurposeSwap): the two robots, or the robot and the station, take
// turns around the old bin.
// PIN: TestFit_IsTheEdgesPlanOrADifferenceWrittenDown
const purposeSwap = "swap"

// Spare is what a kept spot offers the fetch that names it.
type Spare int

const (
	// SpareNone: nothing the fetch may take, and nothing coming.
	SpareNone Spare = iota
	// SpareStands: a bin the fetch may take stands there, free or this order's.
	SpareStands
	// SpareComes: an order that holds a bin is bringing it there.
	SpareComes
)

// Floor is what Fit asks of the floor, read once for a pass.
type Floor struct {
	// Line is the process's node, blank for an order that names none. LineBare
	// is that no bin stands there and none is coming.
	Line     string
	LineBare bool
	// Spares is each kept spot a fetch of the plan names (Step.SpareNode).
	Spares map[string]Spare
	// InTheWay is each node a lift of the plan is to clear (Step.IfThere) that a
	// bin stands in the way on.
	InTheWay map[string]InTheWay
	// Part is the order's own part, which a fetch that names none brings.
	Part string
}

// InTheWay is a bin that stands where a robot is to hold: the one the lift there
// takes, and the home it is set down at; or Say, the operator's sentence for one
// that cannot be moved yet, for which the plan waits.
type InTheWay struct {
	Bin  int64
	Home string
	Say  string
}

// AsSent is the plan steps was fitted from, with what was chosen for each step
// since (a group's slot, a stamp) on the step it came from; steps itself when
// it was not fitted. It is what an order that waits is stored as.
// PIN: TestAsSent_KeepsWhatWasChosenSince
func AsSent(steps []Step) []Step {
	at := slices.IndexFunc(steps, func(s Step) bool { return s.Sent != nil })
	if at < 0 {
		return steps
	}
	sent := slices.Clone(steps[at].Sent)
	for _, s := range steps {
		if s.From > 0 && s.From <= len(sent) {
			i := s.From - 1
			s.Sent, s.From = nil, 0
			sent[i] = s
		}
	}
	return sent
}

// SentAt is where step i of steps stands in the plan as sent, -1 for one Fit
// made or moved to another node.
func SentAt(steps []Step, i int) int {
	if !slices.ContainsFunc(steps, func(s Step) bool { return s.Sent != nil }) {
		return i
	}
	return steps[i].From - 1
}

// Fit leaves out of a plan each step the floor has already done:
//
//   - a lift that clears a node (Step.IfThere), and its set-down, where nothing
//     stands in the way; where a bin does, they take that bin home;
//   - the lift of an old bin the line does not hold, with every later step that
//     carries it, and then the swap's waits, unless the two legs still meet at
//     a node (legsMeet) or the wait is marked to stay (Step.KeepWait);
//   - a fetch whose bin stands on the kept spot it names: the plan's own lift
//     there takes that bin, or the fetch itself moves to the spot;
//   - a set-down whose own lift now follows at once.
//
// partner is the other leg of a pair as sent, nil for none. waitsAt names a node
// the plan waits for: a bin is on its way there, or one there cannot be moved yet.
// steps is not changed, and comes back where nothing of it is done; a plan Fit
// changed carries it (Step.Sent), with the bin and the home chosen. It never asks
// the swap type.
//
// PIN: TestFit_IsTheEdgesPlanOrADifferenceWrittenDown
func Fit(steps, partner []Step, f Floor) (fitted []Step, waitsAt string) {
	steps, waitsAt = namesInTheWay(steps, f)
	if waitsAt != "" {
		return steps, waitsAt
	}
	out := slices.Clone(steps)
	for i := range out {
		out[i].From = i + 1
	}
	out = withoutClearing(out, f)
	left := false
	if f.LineBare {
		out, left = withoutOldBin(out, f.Line)
	}
	for _, s := range out {
		if namesSpare(s) && f.Spares[s.SpareNode] == SpareComes {
			return steps, s.SpareNode
		}
	}
	out = takeSpares(out, f)
	if f.LineBare {
		other, otherLeft := withoutOldBin(partner, f.Line)
		if (left || otherLeft) && !legsMeet(out, other) {
			out = slices.DeleteFunc(out, func(s Step) bool {
				return s.Action == protocol.ActionWait && s.Purpose == purposeSwap && !s.KeepWait
			})
		}
		out = withoutIdleStops(out)
	}
	if len(out) == len(steps) && !slices.ContainsFunc(out, func(s Step) bool { return s.From == 0 }) {
		return steps, "" // nothing left out and nothing moved
	}
	if len(out) > 0 {
		out[0].Sent = steps
	}
	return out, ""
}

// namesInTheWay is steps with each bin that stands in the way named: its lift
// (Step.IfThere) takes that bin, and the set-down after it is that bin's home.
// waitsAt is the first node whose bin cannot be moved yet, or that one is on its
// way to.
func namesInTheWay(steps []Step, f Floor) (out []Step, waitsAt string) {
	out = steps
	for i, s := range steps {
		if s.Action != protocol.ActionPickup || !s.IfThere {
			continue
		}
		b, there := f.InTheWay[s.Node]
		if b.Say != "" || (!there && f.Spares[s.Node] == SpareComes) {
			return steps, s.Node
		}
		if set := nextAt(steps, i+1, protocol.ActionDropoff, ""); there && set >= 0 {
			out = slices.Clone(out)
			out[i].BinID, out[set].Node, out[set].Group = b.Bin, b.Home, ""
		}
	}
	return out, ""
}

// withoutClearing leaves out each lift that clears a node nothing stands in the
// way on, with its set-down.
func withoutClearing(steps []Step, f Floor) []Step {
	var gone []int
	for i, s := range steps {
		if _, there := f.InTheWay[s.Node]; s.Action == protocol.ActionPickup && s.IfThere && !there {
			gone = append(gone, i, nextAt(steps, i+1, protocol.ActionDropoff, ""))
		}
	}
	return without(steps, gone...)
}

// namesSpare reports a fetch whose bin may stand on a kept spot. The lift that
// brings a bin back (ElseFrom) is none while the plan carries that bin out.
func namesSpare(s Step) bool {
	return s.Action == protocol.ActionPickup && s.SpareNode != "" && s.ElseFrom == ""
}

// MoveLift is steps with lift i at node: this pass's choice of where the bin
// comes from, not the plan's. It is marked as Fit marks a step of its own, so
// AsSent gives the lift back as sent. steps is not changed.
func MoveLift(steps []Step, i int, node string) []Step {
	out := slices.Clone(steps)
	if !slices.ContainsFunc(steps, func(s Step) bool { return s.Sent != nil }) {
		for j := range out {
			out[j].From = j + 1
		}
		out[0].Sent = steps
	}
	out[i].Node, out[i].Group, out[i].From = node, "", 0
	return out
}

// AsksOfLine reports whether Fit asks if line is bare for a plan: it lifts a bin
// there, or it waits out a swap.
func AsksOfLine(steps []Step, line string) bool {
	return line != "" && slices.ContainsFunc(steps, func(s Step) bool {
		return (s.Action == protocol.ActionPickup && s.Node == line) ||
			(s.Action == protocol.ActionWait && s.Purpose == purposeSwap)
	})
}

// takeSpares gives each fetch the bin standing on its kept spot. Where the plan
// sets the fetched bin down on that spot and lifts it there later, both go and
// the later lift names what the fetch did, so it takes no stray; else the
// fetch moves to the spot, and a wait under the bin it fetches moves with it.
func takeSpares(steps []Step, f Floor) []Step {
	for i := 0; i < len(steps); i++ {
		fetch := steps[i]
		if !namesSpare(fetch) || f.Spares[fetch.SpareNode] != SpareStands {
			continue
		}
		take := Step{Action: protocol.ActionPickup, Node: fetch.SpareNode, SpareNode: fetch.SpareNode,
			Empty: fetch.Empty, PayloadCode: cmp.Or(fetch.PayloadCode, f.Part), BinID: fetch.BinID}
		set := nextAt(steps, i+1, protocol.ActionDropoff, "")
		if set < 0 || steps[set].Node != fetch.SpareNode {
			moveFetch(steps, i, take)
			continue
		}
		if lift := nextAt(steps, set+1, protocol.ActionPickup, fetch.SpareNode); lift >= 0 {
			steps[lift] = take
			steps = without(steps, i, set)
			i--
		}
	}
	return steps
}

// moveFetch makes lift i of steps the lift to, which Fit made, and moves a wait
// under the bin it fetches with it.
func moveFetch(steps []Step, i int, to Step) {
	if i > 0 && steps[i-1].Action == protocol.ActionWait && steps[i-1].Node == steps[i].Node {
		steps[i-1].Node, steps[i-1].Group, steps[i-1].From = to.Node, "", 0
	}
	to.From = 0
	steps[i] = to
}

// withoutOldBin leaves out the lift of the bin line does not hold and every
// later step that carries it: its set-down, and its lift and set-down again
// where the plan parks it while the robot sets the new bin on the line. A lift
// at its set-down's node before that is another bin's, the new one fetched from
// where the old ones go; or the lift that was to bring this one back, which
// fetches one from where it names (Step.ElseFrom). left reports that there was
// one. steps is not changed.
// PIN: TestFit_AnOldBinGoesWhereTheNewOneComesFrom
func withoutOldBin(steps []Step, line string) (out []Step, left bool) {
	lift := nextAt(steps, 0, protocol.ActionPickup, line)
	if line == "" || lift < 0 {
		return steps, false
	}
	var gone []int
	for lift >= 0 {
		gone = append(gone, lift)
		set := nextAt(steps, lift+1, protocol.ActionDropoff, "")
		if set < 0 {
			break
		}
		gone = append(gone, set)
		if back := nextAt(steps, set+1, protocol.ActionPickup, steps[set].Node); back >= 0 && steps[back].ElseFrom != "" {
			steps = slices.Clone(steps)
			fetch := steps[back]
			fetch.Node, fetch.Group, fetch.ElseFrom = fetch.ElseFrom, "", ""
			moveFetch(steps, back, fetch)
		}
		filled := nextAt(steps, set+1, protocol.ActionDropoff, line)
		if filled < 0 {
			break
		}
		lift = nextAt(steps, filled+1, protocol.ActionPickup, steps[set].Node)
	}
	return without(steps, gone...), true
}

// legsMeet reports whether one leg sets a bin down where the other lifts one,
// so the two robots still take turns there.
func legsMeet(a, b []Step) bool {
	meets := func(sets, lifts []Step) bool {
		return slices.ContainsFunc(sets, func(s Step) bool {
			return s.Action == protocol.ActionDropoff && nextAt(lifts, 0, protocol.ActionPickup, s.Node) >= 0
		})
	}
	return meets(a, b) || meets(b, a)
}

// withoutIdleStops leaves out a set-down and the plan's own lift of that bin
// right after it: with nothing between them the robot goes straight on. The
// plan's own lift names nothing. One that names a part, an empty, a bin or a
// kept spot fetches another bin, from the market the first was taken to.
// PIN: TestFit_IsTheEdgesPlanOrADifferenceWrittenDown, TestFit_WhatTheTableCannotHold
func withoutIdleStops(steps []Step) []Step {
	for i := 0; i+1 < len(steps); i++ {
		lift := steps[i+1]
		if steps[i].Action == protocol.ActionDropoff && lift.Action == protocol.ActionPickup && steps[i].Node == lift.Node &&
			lift.PayloadCode == "" && !lift.Empty && lift.BinID == 0 && lift.SpareNode == "" {
			steps = without(steps, i, i+1)
			i--
		}
	}
	return steps
}

// nextAt is the index of the first step from i on that does action at node, any
// node when node is blank; -1 for none.
func nextAt(steps []Step, i int, action, node string) int {
	for ; i < len(steps); i++ {
		if steps[i].Action == action && (node == "" || steps[i].Node == node) {
			return i
		}
	}
	return -1
}

// without is steps less the ones at idx.
func without(steps []Step, idx ...int) []Step {
	out := make([]Step, 0, len(steps))
	for i, s := range steps {
		if !slices.Contains(idx, i) {
			out = append(out, s)
		}
	}
	return out
}
