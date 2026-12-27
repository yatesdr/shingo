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
	// Aside is the line's old bin where it stands on a spot the plan sets it down
	// on: a person moved it there. The zero value is none.
	Aside AsideBin
	// Spares is each kept spot a fetch of the plan names (Step.SpareNode).
	Spares map[string]Spare
	// InTheWay is each node a lift of the plan is to clear (protocol.TakesClear)
	// that a bin stands in the way on.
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

// AsideBin is a bin a person set down where the plan was to: the spot, by the name
// the plan gives it, and the bin.
type AsideBin struct {
	Node string
	Bin  int64
}

// Partner is the other leg of a pair: its plan as it stands, and how many of its
// steps its robot has behind it, all of them once its order is over.
type Partner struct {
	Steps []Step
	Done  int
}

// AsSent is the plan steps was fitted from, with what was chosen for each step
// since (a group's slot, a stamp) on the step it came from; steps itself when
// it was not fitted. It is what an order that waits is stored as. The bin a fit
// named on the plan's own lift (Floor.Aside) is the floor's, and does not stay.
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
			if s.Takes == protocol.TakesOwn {
				s.BinID = sent[i].BinID
			}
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

// FirstLift is where lift i of the plan as sent first takes its bin: i itself, or
// for a bin the plan set down there itself, the lift before that set-down.
// PIN: TestFirstLift_IsWhereTheBinStoodBeforeThePlan
func FirstLift(sent []Step, i int) int {
	for i >= 0 && i < len(sent) && sent[i].Takes == protocol.TakesOwn {
		set := lastAt(sent, i, protocol.ActionDropoff, sent[i].Node)
		lift := lastAt(sent, set, protocol.ActionPickup, "")
		if lift < 0 {
			break
		}
		i = lift
	}
	return i
}

// Fit leaves out of a plan each step the floor has already done, by the word on
// each lift (Step.Takes), and each wait it leaves nothing to wait for:
//
//   - clear, and its set-down, where nothing stands in the way; where a bin
//     does, they take that bin home;
//   - old, where the line holds none, with every later step that carries it, or
//     with those up to the spot it was moved to (Floor.Aside), its lift there
//     naming it;
//   - wait, a swap's where the line holds no old bin and either leg was to lift one
//     (liftsOldBin), unless the two have yet to meet at a node (legsMeet) or it is
//     marked to stay (Step.KeepWait);
//   - new, where its bin stands on the kept spot it names: the plan's own lift
//     there takes that bin, or the fetch itself moves to the spot;
//   - own, with the set-down it follows at once.
//
// partner is the other leg of a pair, nil for none. waitsAt names a node the plan
// waits for: a bin is on its way there, or one there cannot be moved yet.
// steps is not changed, and comes back, each lift with its word, where nothing of
// it is done; a plan Fit changed carries it (Step.Sent), with the bin and the home
// chosen. It asks neither the swap type nor, but in WithTakes, the plan's shape.
//
// PIN: TestFit_IsTheEdgesPlanOrADifferenceWrittenDown
// PIN: TestFit_ALegGoesByWhatItsPartnerStillHasToDo
func Fit(steps []Step, partner *Partner, f Floor) (fitted []Step, waitsAt string) {
	steps = WithTakes(steps, f.Line)
	steps, waitsAt = namesInTheWay(steps, f)
	if waitsAt != "" {
		return steps, waitsAt
	}
	out := withoutClearing(numbered(steps), f)
	if f.LineBare {
		out = withoutOldBin(out, f.Line, f.Aside)
	}
	for _, s := range out {
		if namesSpare(s) && f.Spares[s.SpareNode] == SpareComes {
			return steps, s.SpareNode
		}
	}
	out = takeSpares(out, f)
	if f.LineBare {
		swap := liftsOldBin(steps, f.Line) || partner != nil && liftsOldBin(partner.Steps, f.Line)
		if swap && !legsMeet(out, partner.toRun(f.Line)) {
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

// toRun is the steps the leg has yet to run where line is bare, none for no
// partner: not the set-down of an old bin it has lifted, which no leg waits for.
func (p *Partner) toRun(line string) []Step {
	if p == nil {
		return nil
	}
	left := withoutOldBin(numbered(WithTakes(p.Steps, line)), line, AsideBin{})
	return slices.DeleteFunc(left, func(s Step) bool { return s.From > 0 && s.From <= p.Done })
}

// liftsOldBin reports whether the plan steps was fitted from lifts line's old bin,
// done or not. A swap's wait in a pair of plans that lift none waits for something
// else, which a bare line does not answer.
// PIN: TestFit_ASwapsWaitStaysWhereNoLegLiftsAnOldBin
func liftsOldBin(steps []Step, line string) bool {
	return nextLift(WithTakes(AsSent(steps), line), 0, protocol.TakesOld, line) >= 0
}

// numbered is steps with each one's own place in From, counted from 1.
func numbered(steps []Step) []Step {
	out := slices.Clone(steps)
	for i := range out {
		out[i].From = i + 1
	}
	return out
}

// WithTakes is steps with the word (Step.Takes) on each lift that lacks one, as
// the plan was read before there was a word: at the line it is the old bin's; one
// that names nothing, at a node the plan has set a bin down at, is its own; any
// other is a new one's, as is one right after a set-down there, where the old bins
// go to the place the new ones come from. A station older than the word sends
// none, and an order it left under way holds none. steps is not changed.
// PIN: TestFit_AnOlderEdgesPlan, TestFit_AMissingWordIsFilledIn
// EXPIRY: when dispatch.Allocator.dependentSource is gone
func WithTakes(steps []Step, line string) []Step {
	lacks := func(s Step) bool { return s.Action == protocol.ActionPickup && s.Takes == "" }
	if !slices.ContainsFunc(steps, lacks) {
		return steps
	}
	out := slices.Clone(steps)
	setDown := map[string]bool{}
	for i, s := range steps {
		if s.Action == protocol.ActionDropoff {
			setDown[s.Node] = true
		}
		if !lacks(s) {
			continue
		}
		rightAfter := i > 0 && steps[i-1].Action == protocol.ActionDropoff && steps[i-1].Node == s.Node
		switch {
		case line != "" && s.Node == line:
			out[i].Takes = protocol.TakesOld
		case s.Node != "" && setDown[s.Node] && !rightAfter && s.PayloadCode == "" && !s.Empty && s.BinID == 0:
			out[i].Takes = protocol.TakesOwn
		default:
			out[i].Takes = protocol.TakesNew
		}
	}
	return out
}

// namesInTheWay is steps with each bin that stands in the way named: its lift
// (protocol.TakesClear) takes that bin, and the set-down after it is that bin's
// home. waitsAt is the first node whose bin cannot be moved yet, or that one is on
// its way to.
func namesInTheWay(steps []Step, f Floor) (out []Step, waitsAt string) {
	out = steps
	for i, s := range steps {
		if s.Takes != protocol.TakesClear {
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
		if _, there := f.InTheWay[s.Node]; s.Takes == protocol.TakesClear && !there {
			gone = append(gone, i, nextAt(steps, i+1, protocol.ActionDropoff, ""))
		}
	}
	return without(steps, gone...)
}

// namesSpare reports a fetch whose bin may stand on a kept spot. The lift of a bin
// the plan itself brings back is none.
// PIN: TestFit_ACarriedOverBinComesBack
func namesSpare(s Step) bool {
	return s.Takes == protocol.TakesNew && s.SpareNode != ""
}

// MoveLift is steps with lift i at node: this pass's choice of where the bin
// comes from, not the plan's. It is marked as Fit marks a step of its own, so
// AsSent gives the lift back as sent. steps is not changed.
func MoveLift(steps []Step, i int, node string) []Step {
	out := slices.Clone(steps)
	if !slices.ContainsFunc(steps, func(s Step) bool { return s.Sent != nil }) {
		out = numbered(steps)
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
		take := Step{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: fetch.SpareNode, SpareNode: fetch.SpareNode,
			Empty: fetch.Empty, PayloadCode: cmp.Or(fetch.PayloadCode, f.Part), BinID: fetch.BinID}
		set := nextAt(steps, i+1, protocol.ActionDropoff, "")
		if set < 0 || steps[set].Node != fetch.SpareNode {
			moveFetch(steps, i, take)
			continue
		}
		if lift := nextLift(steps, set+1, protocol.TakesOwn, fetch.SpareNode); lift >= 0 {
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
// later step that carries it: its set-down, and the plan's own lift of it there
// with the set-down after. Where that last one is on the line, the bin was to come
// back: its lift fetches a new one, from where it names (Step.ElseFrom). A bin that
// stands aside, on a spot the plan sets it down on, is lifted there, by name, and
// the steps from there on stay. steps is not changed.
// PIN: TestFit_AnOldBinGoesWhereTheNewOneComesFrom, TestFit_ACarriedOverBinComesBack
func withoutOldBin(steps []Step, line string, aside AsideBin) []Step {
	lift := nextLift(steps, 0, protocol.TakesOld, line)
	if line == "" || lift < 0 {
		return steps
	}
	var gone []int
	for lift >= 0 {
		gone = append(gone, lift)
		set := nextAt(steps, lift+1, protocol.ActionDropoff, "")
		if set < 0 {
			break
		}
		gone = append(gone, set)
		lift = nextLift(steps, set+1, protocol.TakesOwn, steps[set].Node)
		if lift < 0 {
			break
		}
		if aside.Bin != 0 && steps[set].Node == aside.Node {
			steps = slices.Clone(steps)
			steps[lift].BinID = aside.Bin
			break
		}
		if to := nextAt(steps, lift+1, protocol.ActionDropoff, ""); to >= 0 && steps[to].Node == line {
			steps = slices.Clone(steps)
			fetch := steps[lift]
			fetch.Takes, fetch.Node, fetch.Group, fetch.ElseFrom = protocol.TakesNew, cmp.Or(fetch.ElseFrom, fetch.Node), "", ""
			moveFetch(steps, lift, fetch)
			break
		}
	}
	return without(steps, gone...)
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
// right after it: with nothing between them the robot goes straight on.
// PIN: TestFit_IsTheEdgesPlanOrADifferenceWrittenDown, TestFit_WhatTheTableCannotHold
func withoutIdleStops(steps []Step) []Step {
	for i := 0; i+1 < len(steps); i++ {
		if set, lift := steps[i], steps[i+1]; set.Action == protocol.ActionDropoff && lift.Takes == protocol.TakesOwn && set.Node == lift.Node {
			steps = without(steps, i, i+1)
			i--
		}
	}
	return steps
}

// nextLift is the index of the first lift from i on that takes such a bin at
// node, -1 for none.
func nextLift(steps []Step, i int, takes protocol.Takes, node string) int {
	for ; i < len(steps); i++ {
		if steps[i].Takes == takes && steps[i].Node == node {
			return i
		}
	}
	return -1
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

// lastAt is the index of the last step before i that does action at node, any
// node when node is blank; -1 for none.
func lastAt(steps []Step, i int, action, node string) int {
	for i--; i >= 0; i-- {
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
