package engine

import (
	"slices"
	"sort"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// ChangeoverSituation classifies what needs to happen at a physical node
// when transitioning between two styles: domain.Situation, decided by
// domain.ChangeoverSituation for the planner and the readiness card alike.
type ChangeoverSituation = domain.Situation

const (
	SituationUnchanged = domain.SituationUnchanged
	SituationEvacuate  = domain.SituationEvacuate
	SituationSwap      = domain.SituationSwap
	SituationDrop      = domain.SituationDrop
	SituationAdd       = domain.SituationAdd
)

// ChangeoverNodeDiff represents the material change needed at a single physical
// node during a changeover.
type ChangeoverNodeDiff struct {
	CoreNodeName string
	Situation    ChangeoverSituation
	FromClaim    *processes.NodeClaim // nil for "add" situations
	ToClaim      *processes.NodeClaim // nil for "drop" situations
	// NothingToTake marks a Drop planned Unchanged because the node holds no
	// bin (ApplyNodeState): it orders nothing and is still a changing node, as
	// AlreadyDone is (changesNode), so START waits for or cancels the leaving
	// style's orders there.
	NothingToTake bool
	// AlreadyDone marks a node the claims say changes but which already holds
	// the incoming style's part (ApplyNodeState): planned Unchanged, so it
	// moves nothing, yet still a CHANGING node to the start's gates, so an
	// order the outgoing style left at it is cancelled or blocks the start
	// rather than delivering the old part onto a node the new style runs.
	AlreadyDone bool
}

// DiffStyleClaims computes the material changes needed at each physical node
// when transitioning from one style to another: one diff per node either style
// claims, its situation domain.ChangeoverSituation's.
func DiffStyleClaims(fromClaims, toClaims []processes.NodeClaim) []ChangeoverNodeDiff {
	fromMap := make(map[string]*processes.NodeClaim, len(fromClaims))
	for i := range fromClaims {
		fromMap[fromClaims[i].CoreNodeName] = &fromClaims[i]
	}
	toMap := make(map[string]*processes.NodeClaim, len(toClaims))
	for i := range toClaims {
		toMap[toClaims[i].CoreNodeName] = &toClaims[i]
	}

	// Collect all unique node names
	nodeSet := make(map[string]bool)
	for name := range fromMap {
		nodeSet[name] = true
	}
	for name := range toMap {
		nodeSet[name] = true
	}

	// Sorted, for the same reason the fan-out below sorts its positions: a
	// plan built twice over the same rows must read the same — the seam's
	// agreement pin compares two plans whole, and the composer's preview is
	// compared byte for byte against the preview of the saved style. Map order
	// was never a contract any caller could hold.
	names := make([]string, 0, len(nodeSet))
	for name := range nodeSet {
		names = append(names, name)
	}
	sort.Strings(names)

	var diffs []ChangeoverNodeDiff
	for _, name := range names {
		from, to := fromMap[name], toMap[name]
		diffs = append(diffs, ChangeoverNodeDiff{
			CoreNodeName: name,
			Situation:    domain.ChangeoverSituation(from, to),
			FromClaim:    from,
			ToClaim:      to,
		})
	}
	return diffs
}

// pressPositionSwapMode is the planner's local name for
// domain.SwapModePressPosition, the marker on every synthesized per-position
// claim, so the planner routes it to the per-position builder rather than the
// press-index branch. The station view derives the same claim
// (domain.SynthesizePositionClaim). It is never persisted: UpsertClaim rejects it.
const pressPositionSwapMode = domain.SwapModePressPosition

// PlanPressPositions is the one pass that decides every press position either
// style names (NodeClaim.Positions), outgoing or incoming, front or back, same
// mode or cross mode: at most one diff each, by one rule over its two claims
// (pressPosition), the situation domain.ChangeoverSituation's. A position both
// styles use gets its tool-change treatment when marked, its own swap when the
// carrier type changes (binTypesDiffer) or the bin is wrong for the entering
// style (binsRight), else the index handles it; one only the leaving style
// uses is a drop; one only the entering style uses is an add, or the
// per-position swap when a bin is there (enteringOnlyBin). The rules, with
// position-by-position planning (splitsPerPosition), are docs/changeover-rules.md, rules 1, 2 and 9.
// PIN: TestChangeoverRules_9_TheIndexShiftsOnlyIntoAnIndexOnItsPositions, TestChangeoverRules_2_APressBackTheOtherStyleUsesIsSwapped, TestPressPositions_ANewPositionReadsCoresRecord
func PlanPressPositions(diffs []ChangeoverNodeDiff, binTypes map[string]string, state func(coreNode string) NodeState) []ChangeoverNodeDiff {
	bin := func(n string) bool { return enteringOnlyBin(state, n) }
	ownFrom, ownTo := ownClaims(diffs)
	backFrom, backTo := pressBacks(diffs)
	out := make([]ChangeoverNodeDiff, 0, len(diffs))
	split := map[string]bool{}
	fromSplit := map[int]bool{}
	// decide plans one position by itself, once (rule 1), with each style's
	// claim AT the position: the one on its own node first (a paired
	// Sequential A/B's other position, a one-position claim on a press's back),
	// else the press's own.
	decide := func(pos string, from, to *processes.NodeClaim) {
		if split[pos] {
			return
		}
		split[pos] = true
		if pd, ok := pressPosition(pos, claimAt(ownFrom, from, pos), claimAt(ownTo, to, pos), true, binTypes, bin); ok {
			fromSplit[len(out)] = true
			out = append(out, pd)
		}
	}
	for _, d := range diffs {
		switch {
		case splitsPerPosition(d, binTypes, state):
			for _, pos := range cellPositions(d.FromClaim, d.ToClaim) {
				decide(pos, d.FromClaim, d.ToClaim)
			}
		case d.Situation == SituationDrop && d.ToClaim == nil && backTo[d.CoreNodeName] != nil,
			d.Situation == SituationAdd && d.FromClaim == nil && backFrom[d.CoreNodeName] != nil:
			// The other style's press names this node as its back.
			decide(d.CoreNodeName, backFrom[d.CoreNodeName], backTo[d.CoreNodeName])
		case d.Situation == SituationAdd && d.FromClaim == nil && d.ToClaim.IsPressIndex() && bin(d.CoreNodeName):
			// The incoming press's own front, which no outgoing claim stands
			// on: DiffStyleClaims made it the Add, and a bin there makes it the
			// swap, as at every incoming-only position.
			out = append(out, incomingSwap(d.ToClaim, d.CoreNodeName))
		default:
			out = append(out, d)
		}
	}
	// A position a split cell decided is decided once: the diff its own claim
	// made there goes.
	kept := out[:0:0]
	for i, d := range out {
		if fromSplit[i] || !split[d.CoreNodeName] {
			kept = append(kept, d)
		}
	}
	return append(kept, unplannedPositions(kept, diffs, binTypes, bin)...)
}

// enteringOnlyBin is the one answer to "is there a bin on this node" (binOnNode,
// through state) at a position only the entering style uses: Core's record
// reading a bin plans the per-position swap, reading none the plain delivery.
// Where the Edge's copy of Core's record cannot answer, this one caller plans
// what it planned before, from the seat: the swap only when a bin is bound
// there, else the delivery. Every other asker reads "cannot answer" as a bin.
// PIN: TestPressPositions_ANewBackPositionIsDeliveredToUnlessABinIsBound, TestPressPositions_ANewPositionReadsCoresRecord
func enteringOnlyBin(state func(string) NodeState, n string) bool {
	if state == nil {
		return false
	}
	st := state(n)
	switch st.answer() {
	case binThere:
		return true
	case binNone:
		return false
	}
	return st.Seat == SeatBin
}

// pressBacks is, for each style, the press claim whose back each node is
// (DependentPositions), from the diffs: the first in the diffs' name order,
// where two presses of a style share a back.
func pressBacks(diffs []ChangeoverNodeDiff) (from, to map[string]*processes.NodeClaim) {
	from, to = map[string]*processes.NodeClaim{}, map[string]*processes.NodeClaim{}
	for i := range diffs {
		for _, pos := range diffs[i].FromClaim.DependentPositions() {
			if from[pos] == nil {
				from[pos] = diffs[i].FromClaim
			}
		}
		for _, pos := range diffs[i].ToClaim.DependentPositions() {
			if to[pos] == nil {
				to[pos] = diffs[i].ToClaim
			}
		}
	}
	return from, to
}

// ownClaims is, for each style, the claim on each node as its own (its
// CoreNodeName), from the diffs.
func ownClaims(diffs []ChangeoverNodeDiff) (from, to map[string]*processes.NodeClaim) {
	from, to = map[string]*processes.NodeClaim{}, map[string]*processes.NodeClaim{}
	for i := range diffs {
		if c := diffs[i].FromClaim; c != nil {
			from[c.CoreNodeName] = c
		}
		if c := diffs[i].ToClaim; c != nil {
			to[c.CoreNodeName] = c
		}
	}
	return from, to
}

// claimAt is the style's claim at pos within a split cell: the claim on pos as
// its own, else cell if it names pos among its positions.
func claimAt(own map[string]*processes.NodeClaim, cell *processes.NodeClaim, pos string) *processes.NodeClaim {
	if c := own[pos]; c != nil {
		return c
	}
	return claimNaming(cell, pos)
}

// splitsPerPosition reports whether a diff's cell is planned position by
// position rather than by the press's own swap (PlanPressPositions).
func splitsPerPosition(d ChangeoverNodeDiff, binTypes map[string]string, state func(coreNode string) NodeState) bool {
	return shouldFanOutPressIndex(d, binTypes) || pressHasVacantPosition(d, state)
}

// pressHasVacantPosition reports whether a press-index Swap's or tooling
// Evacuate's outgoing positions include one that holds no bin by the one
// answer to "is there a bin on this node" (NodeState.Empty, binOnNode: Core's
// record and no landing just now), REQUEST's answer, never the seat's. Unsure
// reads a bin, as it does on REQUEST.
func pressHasVacantPosition(d ChangeoverNodeDiff, state func(coreNode string) NodeState) bool {
	if state == nil || (d.Situation != SituationSwap && d.Situation != SituationEvacuate) ||
		!d.FromClaim.IsPressIndex() || !d.ToClaim.IsPressIndex() {
		return false
	}
	occupancy := map[string]bool{}
	for _, n := range d.FromClaim.Positions() {
		occupancy[n] = !state(n).Empty
	}
	lineVacant, paired := vacantPositions(d.FromClaim, occupancy)
	return lineVacant || len(paired) > 0
}

// binTypesDiffer reports whether two claims' payloads resolve to different bin
// type codes: the index can shift bins across positions only when the geometry
// matches, so it decides whether a position rides the index or is evacuated
// and refilled by itself. An unresolved code ("", no catalog row) is unknown,
// read as same: a carrier that really changes keeps the old type at the index,
// the exposure of reading bin types from the catalog. Both fan-out passes call
// this one predicate.
func binTypesDiffer(from, to *processes.NodeClaim, binTypes map[string]string) bool {
	if from == nil || to == nil {
		return false
	}
	fromBT, toBT := binTypes[from.PayloadCode], binTypes[to.PayloadCode]
	if fromBT == "" || toBT == "" {
		return false
	}
	return fromBT != toBT
}

// binTypesKnownSame is binTypesDiffer's positive twin: both codes resolved and
// equal, from the same map. It is not !binTypesDiffer: the sequential reuse
// skip acts on it by skipping a side, so it demands a positive answer (no
// catalog, no skip); the degraded direction is a redundant swap.
// PIN: TestSequentialReuseSkip_NoCatalogAnswerBuildsBothOrders
func binTypesKnownSame(from, to *processes.NodeClaim, binTypes map[string]string) bool {
	if from == nil || to == nil {
		return false
	}
	fromBT, toBT := binTypes[from.PayloadCode], binTypes[to.PayloadCode]
	if fromBT == "" || toBT == "" {
		return false // no catalog answer — do not skip
	}
	return fromBT == toBT
}

// ApplySequentialReuseShortcut turns a produce sequential press's parked-side
// Swap into Unchanged when the two styles ride the same carrier: the parked
// side holds an empty of the running style's carrier, which is the empty the
// entering style wants, so swapping it is a trip that moves nothing. Produce on
// both sides only: a consume parked side holds the leaving style's material,
// and an entering consume style wants a full. It keys on bin-type fit
// (binTypesKnownSame), never on payload, since empties have no style.
// PIN: TestSequentialReuseSkip_SameCarrierProduceSkipsTheParkedSide, TestSequentialReuseSkip_NeverSkipsConsume, TestSequentialReuseSkip_ARoleChangeSwapsTheParkedSide
func ApplySequentialReuseShortcut(
	diffs []ChangeoverNodeDiff, binTypes map[string]string, activePull map[string]bool,
) []ChangeoverNodeDiff {
	out := make([]ChangeoverNodeDiff, 0, len(diffs))
	for _, d := range diffs {
		if !sequentialParkedSideReuses(d, binTypes, activePull) {
			out = append(out, d)
			continue
		}
		d.Situation = SituationUnchanged
		out = append(out, d)
	}
	return out
}

// sequentialParkedSideReuses is the predicate above, as one readable question.
func sequentialParkedSideReuses(
	d ChangeoverNodeDiff, binTypes map[string]string, activePull map[string]bool,
) bool {
	if d.Situation != SituationSwap || d.FromClaim == nil || d.ToClaim == nil {
		return false
	}
	if d.FromClaim.ABPartner() == "" {
		return false
	}
	if d.FromClaim.Role != protocol.ClaimRoleProduce || d.ToClaim.Role != protocol.ClaimRoleProduce {
		// Consume always changes over; and the empty standing there is the one
		// the entering style wants only when it too produces there
		// (TestSequentialReuseSkip_ARoleChangeSwapsTheParkedSide).
		return false
	}
	if !binTypesKnownSame(d.FromClaim, d.ToClaim, binTypes) {
		return false
	}
	inactive, _ := resolveSequentialActivePull(d.FromClaim, activePull)
	return inactive != "" && d.CoreNodeName == inactive
}

// shouldFanOutPressIndex reports whether the diff is a press-index
// changeover that is planned position by position: rule 9's press does not
// shift (pressShifts), or it is a tool change (the outgoing claim marks a
// position). A tool change never indexes: each marked position is cleared on
// its own and each unmarked one gets its own ordinary changeover, so the
// whole-cell index pair is never built for a marked press.
func shouldFanOutPressIndex(d ChangeoverNodeDiff, binTypes map[string]string) bool {
	if d.Situation != SituationSwap && d.Situation != SituationEvacuate {
		return false
	}
	if d.FromClaim == nil || d.ToClaim == nil {
		return false
	}
	if !d.FromClaim.FeedsForward() {
		return false
	}
	return !pressShifts(d.FromClaim, d.ToClaim, binTypes) || domain.StagedToolingChangeover(d.FromClaim)
}

// pressShifts is rule 9: an index press shifts at a changeover, as its own
// swap does, only into an Index press on the same positions (the same front,
// the diff's node, and the same back), on carrier types that fit
// (binTypesDiffer), when the bins it moves forward are right for the entering
// style (binsRight). In every other case there is no shift: every press
// position is planned by itself.
func pressShifts(from, to *processes.NodeClaim, binTypes map[string]string) bool {
	return to.IsPressIndex() && from.PairedCoreNode == to.PairedCoreNode && !binTypesDiffer(from, to, binTypes) &&
		binsRight(from, to)
}

// binsRight reports whether the bin a press claim's back holds in its steady
// state is right for the entering claim: the same role, and an empty on a
// produce press (an empty is no part's) or, on a consume press, a full of the
// entering part. A consume press changing part holds a full of the leaving part
// there, and moving it forward puts the old part at the line. Bin types are
// binTypesDiffer's question.
func binsRight(from, to *processes.NodeClaim) bool {
	return from.Role == to.Role && (from.Role == protocol.ClaimRoleProduce || from.PayloadCode == to.PayloadCode)
}

// cellPositions is every position a split cell's two claims stand on, the
// outgoing claim's first (front, paired), then those only the
// incoming claim stands on, in its order (standsOn).
func cellPositions(from, to *processes.NodeClaim) []string {
	out := standsOn(from)
	for _, pos := range standsOn(to) {
		if !slices.Contains(out, pos) {
			out = append(out, pos)
		}
	}
	return out
}

// standsOn is the positions a claim's own swap works: its own node and, on an
// index press, the positions behind it (DependentPositions). A Sequential A/B
// position's partner is its own claim's, and a paired name on any other type
// is no position of its swap.
func standsOn(c *processes.NodeClaim) []string {
	if c == nil {
		return nil
	}
	return append(nonBlankNode(c.CoreNodeName), c.DependentPositions()...)
}

func nonBlankNode(n string) []string {
	if n == "" {
		return nil
	}
	return []string{n}
}

// claimNaming is c when its swap stands on pos (standsOn), else nil.
func claimNaming(c *processes.NodeClaim, pos string) *processes.NodeClaim {
	if slices.Contains(standsOn(c), pos) {
		return c
	}
	return nil
}

// pressPosition is PlanPressPositions' one rule for one press position: from
// and to are the outgoing and incoming claims that name it, nil for a style
// that does not, and split says the cell is planned position by position. ok
// false plans nothing there: the index handles it, or, on a cell that is not
// split, the claims leave it unchanged.
func pressPosition(pos string, from, to *processes.NodeClaim, split bool, binTypes map[string]string,
	bin func(string) bool) (ChangeoverNodeDiff, bool) {
	pf, pt := synthesizePressPositionClaim(from, pos), synthesizePressPositionClaim(to, pos)
	var d ChangeoverNodeDiff
	switch {
	case from != nil && to != nil:
		switch {
		case split || domain.MarksNode(from, pos):
			d = ChangeoverNodeDiff{CoreNodeName: pos, Situation: domain.ChangeoverSituation(pf, pt), FromClaim: pf, ToClaim: pt}
		case binTypesDiffer(from, to, binTypes) || !binsRight(from, to):
			d = ChangeoverNodeDiff{CoreNodeName: pos, Situation: SituationSwap, FromClaim: pf, ToClaim: pt}
		default:
			return ChangeoverNodeDiff{}, false // the index handles it
		}
	case from != nil:
		d = ChangeoverNodeDiff{CoreNodeName: pos, Situation: domain.ChangeoverSituation(pf, nil), FromClaim: pf}
	case to != nil:
		d = ChangeoverNodeDiff{CoreNodeName: pos, Situation: domain.ChangeoverSituation(nil, pt), ToClaim: pt}
		if d.Situation == SituationAdd && bin(pos) {
			d = incomingSwap(to, pos)
		}
	default:
		return ChangeoverNodeDiff{}, false
	}
	if !split && d.Situation == SituationUnchanged {
		return ChangeoverNodeDiff{}, false
	}
	return d, true
}

// incomingSwap is the per-position swap at a position only the incoming style
// uses, with a bin bound there: both claims the incoming claim's at pos
// (buildPressIndexPerPositionSwap builds nothing for a nil from-claim), so the
// bound carrier goes to the incoming claim's outbound and the new one comes.
func incomingSwap(to *processes.NodeClaim, pos string) ChangeoverNodeDiff {
	return ChangeoverNodeDiff{CoreNodeName: pos, Situation: SituationSwap,
		FromClaim: synthesizePressPositionClaim(to, pos), ToClaim: synthesizePressPositionClaim(to, pos)}
}

// synthesizePressPositionClaim is the planner's local name for
// domain.SynthesizePositionClaim; the station view derives per-position claims
// through the same function.
func synthesizePressPositionClaim(parent *processes.NodeClaim, coreNodeName string) *processes.NodeClaim {
	return domain.SynthesizePositionClaim(parent, coreNodeName)
}

// unplannedPositions is PlanPressPositions' rule over every position a press
// claim names beyond its own node (DependentPositions) that no planned diff
// stands on: the extension positions of a press dropped, added, resized, moved
// to another front or changed to another mode, which DiffStyleClaims, keyed on
// each claim's own node, never sees. It is the only place the two sides of a
// back shared across a front that moves meet (a press changing to another
// carrier type left both back positions unplanned before it). In name order,
// so a plan built twice reads the same.
func unplannedPositions(planned, diffs []ChangeoverNodeDiff, binTypes map[string]string, bin func(string) bool) []ChangeoverNodeDiff {
	covered := make(map[string]bool, len(planned))
	for _, d := range planned {
		covered[d.CoreNodeName] = true
	}
	from, to := map[string]*processes.NodeClaim{}, map[string]*processes.NodeClaim{}
	for i := range diffs {
		for _, pos := range diffs[i].FromClaim.DependentPositions() {
			from[pos] = diffs[i].FromClaim
		}
		for _, pos := range diffs[i].ToClaim.DependentPositions() {
			to[pos] = diffs[i].ToClaim
		}
	}
	names := make([]string, 0, len(from)+len(to))
	for pos := range from {
		names = append(names, pos)
	}
	for pos := range to {
		if from[pos] == nil {
			names = append(names, pos)
		}
	}
	sort.Strings(names)
	var out []ChangeoverNodeDiff
	for _, pos := range names {
		if covered[pos] {
			continue
		}
		if d, ok := pressPosition(pos, from[pos], to[pos], false, binTypes, bin); ok {
			out = append(out, d)
		}
	}
	return out
}

// DrainState is what the runtime can say about the bin at a position: drained,
// not drained, or unknown, the zero value. An unwired press counter reads 0
// forever, so a bool would say drained at every position of that press; a
// caller with no reader, or a case that falls through, answers unknown, and the
// shortcut never skips on unknown.
type DrainState int

const (
	// DrainUnknown: there is no counter reading to trust — no counter wired on
	// the process, no process_nodes row, no runtime row, or no bin bound at the
	// position, so "is the bin drained" has no answer.
	DrainUnknown DrainState = iota
	// Drained: a wired counter says no parts remain in the bin at this position.
	Drained
	// NotDrained: a wired counter says parts remain.
	NotDrained
)

// ApplyReuseCompatibleBinsShortcut rewrites Swap and Evacuate diffs to
// Unchanged when the from-claim is press-index, both claims are produce, the
// to-claim shares the payload, and the bin at the node is drained (drainState):
// the press keeps the same bin, with no robot trip. It is a post-processor over
// DiffStyleClaims, so the planner stays pure, with no opt-in. Unknown never
// skips, and a nil drainState makes no shortcut. Drained is not Core's empty
// (binDrainedAtCoreNode).
// PIN: TestApplyReuseCompatibleBinsShortcut_SkipsWhenAllConditionsMet, TestApplyReuseCompatibleBinsShortcut_SkipsWithoutAnOptIn, TestApplyReuseCompatibleBinsShortcut_UnknownDrainStateNeverSkips
func ApplyReuseCompatibleBinsShortcut(diffs []ChangeoverNodeDiff, drainState func(coreNodeName string) DrainState) []ChangeoverNodeDiff {
	if drainState == nil {
		return diffs
	}
	for i := range diffs {
		d := &diffs[i]
		if d.FromClaim == nil || d.ToClaim == nil {
			continue
		}
		if d.Situation != SituationSwap && d.Situation != SituationEvacuate {
			continue
		}
		if !d.FromClaim.IsPressIndex() {
			continue
		}
		// Produce only: a drained produce bin is one the next style goes on
		// filling, a drained consume bin is a starved line that the
		// changeover's swap is there to feed.
		// PIN: TestApplyReuseCompatibleBinsShortcut_ConsumeNeverSkips
		if d.FromClaim.Role != protocol.ClaimRoleProduce || d.ToClaim.Role != protocol.ClaimRoleProduce {
			continue
		}
		if d.FromClaim.PayloadCode != d.ToClaim.PayloadCode {
			continue
		}
		if drainState(d.CoreNodeName) != Drained {
			continue
		}
		d.Situation = SituationUnchanged
	}
	return diffs
}

// NodeState is what the changeover planner reads about a node before it
// plans it: the seat (a bin bound, none, or unknown), the part the carrier on
// it is (the lineside identity, written only through recordLinesideCarrier),
// and the counter's word on whether that carrier is drained. One reader
// (Engine.nodeStateAt) serves every rule below and the start gate's seat read.
type NodeState struct {
	Seat      Seat
	Part      string
	PartKnown bool
	Drain     DrainState
	// Empty is the one answer to "is there a bin on this node" (binOnNode)
	// reading no bin: Core's bins record reads it holding none and this Edge
	// recorded no landing there just now. False when unsure, and so in the zero
	// NodeState. The empty rule reads it, never Seat.
	Empty bool
	// Answered is the one answer not being "cannot answer" (the Edge's copy of
	// Core's record answered, or a landing just now): with Empty false, a bin.
	// False in the zero NodeState.
	Answered bool
}

// answer is the one answer at the node, three ways (binAnswer): Empty reads
// no bin; else Answered reads a bin; else the copy cannot answer. A NodeState
// built with Empty alone reads no bin, and the zero NodeState cannot answer.
func (s NodeState) answer() binAnswer {
	switch {
	case s.Empty:
		return binNone
	case s.Answered:
		return binThere
	}
	return binUnanswered
}

// ApplyNodeState plans each changing node from what stands on it, in one pass
// over one reader (docs/changeover-rules.md, "Reading the line"). A Swap whose
// seat says its carrier has gone becomes Add, as does one press position's
// tooling Evacuate: a lift at an empty node holds at Core. A Swap or Add whose
// one-position consume node already holds the entering style's known, undrained
// part, by the one answer (binOnNode), is planned Unchanged and AlreadyDone, so
// a changeover planned again after a cancel does not swap a finished node.
// Every other Evacuate is left as it is; a nil state changes nothing.
// PIN: TestApplyNodeState, TestApplyNodeState_EmptyIsAdd_ThreeAnswers
func ApplyNodeState(diffs []ChangeoverNodeDiff, state func(coreNodeName string) NodeState) []ChangeoverNodeDiff {
	if state == nil {
		return diffs
	}
	for i := range diffs {
		d := &diffs[i]
		if d.Situation == SituationDrop {
			// Nothing to take away: the drop orders nothing, and the node stays a
			// changing one (NothingToTake), so START still waits for or cancels
			// the leaving style's orders there.
			if state(d.CoreNodeName).Empty {
				d.Situation, d.NothingToTake = SituationUnchanged, true
			}
			continue
		}
		if d.ToClaim == nil {
			continue
		}
		// One position's tooling Evacuate (a split press's position, or a marked
		// position of a one-position claim on any line) takes the empty rule and
		// never the done rule. A whole press's Evacuate is left as it is.
		positionEvacuate := d.Situation == SituationEvacuate &&
			(d.ToClaim.SwapMode == pressPositionSwapMode || !d.ToClaim.WorksSecondPosition())
		if d.Situation != SituationSwap && d.Situation != SituationAdd && !positionEvacuate {
			continue
		}
		st := state(d.CoreNodeName)
		if st.Empty && (d.Situation == SituationSwap || positionEvacuate) {
			d.Situation = SituationAdd
			continue
		}
		if !positionEvacuate && holdsTheIncomingPart(*d, st) {
			d.Situation = SituationUnchanged
			d.AlreadyDone = true
		}
	}
	return diffs
}

func holdsTheIncomingPart(d ChangeoverNodeDiff, st NodeState) bool {
	onePositionConsume := func(c *processes.NodeClaim) bool {
		return c.Role == protocol.ClaimRoleConsume && c.PairedCoreNode == ""
	}
	if !onePositionConsume(d.ToClaim) || (d.FromClaim != nil && !onePositionConsume(d.FromClaim)) {
		return false
	}
	// A bin there is the one answer's (binOnNode); which part it is, the seat's
	// alone (the part on the line, recorded while it binds a carrier).
	return !st.Empty && st.Seat == SeatBin && st.PartKnown && st.Part != "" &&
		st.Part == d.ToClaim.PayloadCode && st.Drain != Drained
}
