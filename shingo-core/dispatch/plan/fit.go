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
	// Part is the order's own part, which a fetch that names none brings.
	Part string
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

// SentAt is where step i of steps stands in the plan as sent, -1 for a step Fit
// made.
func SentAt(steps []Step, i int) int {
	if !slices.ContainsFunc(steps, func(s Step) bool { return s.Sent != nil }) {
		return i
	}
	return steps[i].From - 1
}

// Fit leaves out of a plan each step the floor has already done:
//
//   - a fetch whose bin stands on the kept spot it names: the plan's own lift
//     there takes that bin, or the fetch itself moves to the spot;
//   - the lift of an old bin the line does not hold, with every later step that
//     carries it, and then the swap's waits, unless the two legs still meet at
//     a node (legsMeet) or the wait is marked to stay (Step.KeepWait);
//   - a set-down whose lift now follows at once.
//
// partner is the other leg of a pair as sent, nil for none: each leg is fitted
// knowing what the other keeps. waitsAt names the spot a bin is on its way to,
// where the plan waits for it. steps is not changed, and is what comes back when
// the floor has done nothing of it; a plan it changed carries steps (Step.Sent).
//
// It never asks the swap type.
//
// PIN: TestFit_IsTheEdgesPlanOrADifferenceWrittenDown
func Fit(steps, partner []Step, f Floor) (fitted []Step, waitsAt string) {
	for _, s := range steps {
		if s.Action == protocol.ActionPickup && s.SpareNode != "" && f.Spares[s.SpareNode] == SpareComes {
			return steps, s.SpareNode
		}
	}
	out := slices.Clone(steps)
	for i := range out {
		out[i].From = i + 1
	}
	out = takeSpares(out, f)
	if f.LineBare {
		var left bool
		out, left = withoutOldBin(out, f.Line)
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
		if fetch.Action != protocol.ActionPickup || fetch.SpareNode == "" || f.Spares[fetch.SpareNode] != SpareStands {
			continue
		}
		take := Step{Action: protocol.ActionPickup, Node: fetch.SpareNode, SpareNode: fetch.SpareNode,
			Empty: fetch.Empty, PayloadCode: cmp.Or(fetch.PayloadCode, f.Part), BinID: fetch.BinID}
		set := nextAt(steps, i+1, protocol.ActionDropoff, "")
		if set < 0 || steps[set].Node != fetch.SpareNode {
			if i > 0 && steps[i-1].Action == protocol.ActionWait && steps[i-1].Node == fetch.Node {
				steps[i-1].Node, steps[i-1].Group, steps[i-1].From = fetch.SpareNode, "", 0
			}
			steps[i] = take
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

// withoutOldBin leaves out the lift of the bin line does not hold and every
// later step that carries it: its set-down, and its lift and set-down again
// where the plan parks it while the robot sets the new bin on the line. A lift
// at its set-down's node before that is another bin's: the new one fetched from
// where the old ones go. left reports that there was one.
// PIN: TestFit_AnOldBinGoesWhereTheNewOneComesFrom
func withoutOldBin(steps []Step, line string) (out []Step, left bool) {
	lift := nextAt(steps, 0, protocol.ActionPickup, line)
	if set := nextAt(steps, 0, protocol.ActionDropoff, line); line == "" || lift < 0 || (set >= 0 && set < lift) {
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

// withoutIdleStops leaves out a set-down and the lift of the same bin right
// after it: with nothing between them the robot goes straight on.
func withoutIdleStops(steps []Step) []Step {
	for i := 0; i+1 < len(steps); i++ {
		if steps[i].Action == protocol.ActionDropoff && steps[i+1].Action == protocol.ActionPickup &&
			steps[i].Node == steps[i+1].Node {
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
