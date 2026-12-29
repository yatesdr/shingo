package release

import (
	"fmt"
	"slices"
	"strings"

	"shingo/protocol"
)

// ── The static point ──────────────────────────────────────────────────────

// StaticPoint is where a leg stands against its station waits, from what the
// Edge holds: its status, the station wait Core last staged it at
// (orders.station_wait), its intent, and its waits' purposes.
type StaticPoint struct {
	Ordinal int     // the station wait it is at (AtWait) or heading to
	Purpose Purpose // that wait's purpose; "" past its last station wait
	AtWait  bool    // staged at it
	Driving bool    // in_transit, heading to it
	HasWait bool    // there is such a wait
	// CoreHeld: staged at a wait Core releases (G2) — a lane wait, a vacate
	// hold Core took the station's release into, or a kind this Edge does not
	// know (protocol.IsCoreWaitKind; a newer Core's, never offered as RELEASE).
	CoreHeld bool
	// NoWaits: the leg's plan has no station wait at all (a plain order, or
	// one authored before waits): an act covers it as the doors always did.
	NoWaits bool
}

// PointOf locates a leg. A staged leg is at the station wait Core numbered,
// unless this station's release for that wait has gone out: then, like an
// in_transit leg, it is heading to the one after. An in_transit leg is heading
// to the one after the wait its release was for
// (its intent's) or, with no intent, after the one Core last staged it at, or
// to its first. A leg not yet moving is heading to its first.
func PointOf(status protocol.Status, stationWait *int, waitKind string, intent *Intent, purposes []string) StaticPoint {
	var p StaticPoint
	released := func() int {
		switch {
		case intent != nil && intent.Sent():
			return intent.StationWait + 1
		case stationWait != nil:
			return *stationWait + 1
		}
		return 0
	}
	switch {
	case status == protocol.StatusStaged && waitKind == protocol.WaitKindStation && intent.SentFor(stationWait):
		// RELEASED AT THIS WAIT, still staged: this station's release for it has
		// gone out, and a Core that versions its orders keeps the leg staged until
		// its robot moves (ReleasedFromWait). It is heading to the next wait, as
		// an in_transit leg is, so RELEASE is not offered again and a second
		// press past its last wait is refused.
		p.Ordinal, p.Driving = *stationWait+1, true
	case status == protocol.StatusStaged && waitKind == protocol.WaitKindStation && stationWait != nil:
		p.Ordinal, p.AtWait = *stationWait, true
	case status == protocol.StatusStaged:
		// At a wait Core releases, or staged by a Core that does not number
		// waits: the next station wait is the one after the last released.
		p.Ordinal = released()
		if intent != nil && !intent.Sent() {
			p.Ordinal = intent.StationWait
		}
		p.CoreHeld = protocol.IsCoreWaitKind(waitKind)
		p.AtWait = !p.CoreHeld
	case status == protocol.StatusInTransit:
		p.Ordinal, p.Driving = released(), true
	default:
		p.Ordinal = 0
	}
	p.NoWaits = len(purposes) == 0
	p.HasWait = p.Ordinal < len(purposes)
	if p.HasWait {
		p.Purpose = Purpose(purposes[p.Ordinal])
	}
	return p
}

// ── The fetched point and the act ─────────────────────────────────────────

// LiftDep is one lift dependency: this leg sets a bin down on
// Node, which holds a bin now, and Lifter — its Core sibling — lifts from Node
// before any drop of its own there. CoRelease: Core's answer that the lifter
// is staged at the wait whose next segment lifts there, and this leg fetches
// before it places.
type LiftDep struct {
	Lifter    int64
	Node      string
	CoRelease bool
}

// Point is Core's dynamic half of a leg's release point, fetched once per act.
type Point struct {
	Found      bool
	Enters     []string
	AwaitsLift []LiftDep
}

// ActFacts are the facts of the act itself.
type ActFacts struct {
	Loaded   Need            // NeedChangeover, NeedPoint
	PointErr error           // G3: the act's point could not be fetched
	Points   map[int64]Point // by order id
	// PointRefused (G3): no wait brings the point, so a press is refused with it
	// and not held.
	PointRefused error
	// Cancelling (G10): an open changeover being cancelled changes a position
	// the act releases at, or the act is that changeover's own release (doors
	// 5 and 6). OldAt (G10): the position of a leg a changeover is still
	// clearing, "" for none. ChangeoverErr: the changeover could not be read,
	// so neither is known (G4).
	Cancelling    bool
	OldAt         string
	ChangeoverErr error
}

// NeedPoint is the act's one Core read (releasePoints). NeedChangeover is its
// legs' changeover rows, read off the Edge, before any leg is decided.
const (
	NeedPoint      Need = 1 << 30
	NeedChangeover Need = 1 << 29
)

// ActLeg is one leg of an act: its facts, where it stands, and its press —
// the legs one decision of the operator's covers together (a pair, a
// changeover task), which G1 remembers a not-yet-moving leg for.
type ActLeg struct {
	Leg   Leg
	Point StaticPoint
	Press string
}

// Decision is the act's verdict for one leg.
type Decision struct {
	OrderID  int64
	Index    int // the leg's index in the act
	Verdict  Verdict
	Gate     string
	Sentence string // the hold's or refusal's words, for the panel
	Trunk    LegPlan
	Point    StaticPoint
	Logs     []Log
	// DropIntent: the hold ends the leg's intent (a system-created hold at a
	// live curtain, a pull the release does not offer); the next RELEASE press
	// writes a new one.
	DropIntent bool
}

// Out is a leg outside the act's scope: another decision's wait.
const Out Verdict = 10

// Hold is "not yet": the intent is recorded, the reason shows on the board,
// and the node's next wake re-plans it (engine wakeIntents: a staged report, a
// lift, a sibling's end, the 15 s floor), whatever the hold.
const Hold Verdict = 11

// Kept is a leg a person has released already, whose release has not gone
// (Leg.Kept): the act leaves it its first answer and does nothing for it.
const Kept Verdict = 12

// HeldError is an operator act that released nothing and held at least one
// leg, or found it held by an earlier press (Kept): not a refusal (the press is
// remembered, the robot goes by itself), so it is advisory, and its text is the
// hold's sentence for the toast. Sentences has one for each leg held; the text
// says a reason two legs share once.
// PIN: TestHeldRelease_SaysOnceWhatHoldsBothRobots
type HeldError struct {
	Gate      string
	Sentences []string
}

func (h *HeldError) Error() string {
	var said []string
	for _, s := range h.Sentences {
		if !slices.Contains(said, s) {
			said = append(said, s)
		}
	}
	return strings.Join(said, "; ")
}

// Advisory marks a hold as the system working rather than a fault.
func (h *HeldError) Advisory() bool { return true }

// NewHeldError is a hold reported by a door that releases through another
// act (a changeover node's station button).
func NewHeldError(gate string, sentences []string) error {
	return &HeldError{Gate: gate, Sentences: sentences}
}

// Held returns the plan's HeldError when the act let nothing go and held a
// leg or left one its earlier press, else nil.
func (p ActPlan) Held() error {
	if p.Refusal != nil {
		return nil
	}
	var held *HeldError
	for _, d := range p.Decisions {
		switch d.Verdict {
		case Go:
			return nil
		case Hold, Kept:
			if held == nil {
				held = &HeldError{Gate: d.Gate}
			}
			held.Sentences = append(held.Sentences, d.Sentence)
		}
	}
	if held == nil {
		return nil
	}
	return held
}

// ActPlan is the act's decision: a refusal (nothing recorded), or a decision
// for each leg, in commit order (lifters first).
type ActPlan struct {
	Need      Need
	NeedLeg   int // the leg a per-leg Need is for; -1 for the act
	Purpose   Purpose
	Refusal   error
	Gate      string
	Decisions []Decision
	Logs      []Log
}

// purposeOrder is the order a cell owes its decisions in: a changeover's
// ready before its tooling done; the steady state's swap.
var purposeOrder = []Purpose{PurposeReady, PurposeToolingDone, PurposeSwap}

// PurposeOrder is the order a cell owes its decisions in, for the board's
// buttons.
func PurposeOrder() []Purpose { return append([]Purpose(nil), purposeOrder...) }

// PlanAct decides an act over its leg set: an operator act is refused at the
// first refusal, recording nothing; a re-evaluation holds instead:
//
//  0. G10: an act with a leg that is being ended (by its changeover's cancel,
//     by a changeover clearing its position, by its own cancel sent) is refused
//     (G4 when that changeover cannot be read); a re-evaluation holds each leg
//     it covers, and a sweep leaves out the press whose leg's cancel is sent;
//  1. scope: a leg is covered when its current or next station wait carries
//     the act's purpose (an act with no purpose takes the earliest decision
//     its legs owe); a re-evaluation covers a leg at its intent's wait. G11: a
//     covered leg a person has released already, whose release has not gone,
//     is left as it is;
//  2. the trunk's gates per covered leg (G4, G5, G1 releasable);
//  3. G1: a leg not yet moving holds when another leg goes on the same act
//     (remembered for the other robot of the same press), and is otherwise
//     the per-order click's refusal or a pending leg; G2: a leg at a wait
//     Core releases is held the same way by the pair's press (for its next
//     station wait), refused by the per-order click, and left out otherwise;
//  4. G3: no point from Core holds every leg that would go;
//  5. G6: a curtained node on the point holds (the press is remembered);
//  6. G7: a lift dependency holds unless its lifter goes in this act and Core
//     says they co-release; holds propagate to a fixed point.
func PlanAct(a Act, f ActFacts, legs []ActLeg) ActPlan {
	for i := range legs {
		if !legs[i].Leg.Loaded.Has(NeedOrder) {
			return ActPlan{Need: NeedOrder, NeedLeg: i}
		}
	}
	purpose, explicit := a.Purpose, a.Purpose != ""
	if !explicit && !a.Reevaluation {
		purpose = inferredPurpose(legs)
	}
	plan := ActPlan{Purpose: purpose, NeedLeg: -1}
	if !f.Loaded.Has(NeedChangeover) {
		return ActPlan{Need: NeedChangeover, NeedLeg: -1}
	}
	cgate, cerr, chold := endingGate(a, f, legs)
	if cerr != nil && !a.Reevaluation {
		return ActPlan{Purpose: purpose, NeedLeg: -1, Gate: cgate, Refusal: cerr}
	}
	decisions := make([]Decision, len(legs))
	for i, l := range legs {
		d := Decision{OrderID: l.Leg.OrderID, Index: i, Point: l.Point}
		if leaveAsItIs(a, purpose, explicit, legs, l, &d) {
			decisions[i] = d
			continue
		}
		if l.Leg.ReadErr == nil && l.Point.CoreHeld {
			// The per-order click names this one order, so it answers in
			// Core's words rather than reporting a release that sent nothing.
			// It does not say WHAT Core waits for: a lane, a bin leaving a
			// drop, a table turning, or a kind this build does not know. The
			// board shows Core's reason (the order's cause).
			if !a.passesOverUnreleasable() && !a.Reevaluation {
				return ActPlan{Purpose: purpose, NeedLeg: -1, Gate: G2, Refusal: fmt.Errorf(
					"order %d is waiting on Core, not on the station: Core is holding this order; the board shows why",
					l.Leg.OrderID)}
			}
			d.Verdict, d.Gate = Out, G2
			if a.Origin == OriginStationPair && !a.Reevaluation && covered(a, purpose, explicit, l) {
				// The pair's one RELEASE covers it: pending at Core's wait, it
				// holds for its next station wait as a leg not yet moving does
				// (holdForThePress), and stays out when nothing of the press goes.
				// PIN: TestReleaseS5Pins, TestScenario_TwoRobotSupplyDiggingAtThePress_GoesOnThatPress (integration)
				d.Verdict, d.Trunk = Skip, LegPlan{Verdict: Skip, Gate: G2, Skip: SkipNotReleasable}
			}
			decisions[i] = d
			continue
		}
		if l.Leg.ReadErr == nil && releasedPastLastWait(l.Point) && !a.passesOverUnreleasable() && !a.Reevaluation {
			// Its release is out and carried the bin's count; a second one
			// declares nothing, so the click that names it is told so.
			return ActPlan{Purpose: purpose, NeedLeg: -1, Gate: G1, Refusal: fmt.Errorf(
				"order %d was released already: the robot is moving, and a second release would declare nothing", l.Leg.OrderID)}
		}
		if l.Leg.ReadErr == nil && !covered(a, purpose, explicit, l) {
			d.Verdict, d.Gate = Out, G1
			decisions[i] = d
			continue
		}
		if cerr != nil {
			// A re-evaluation: the press it carries holds.
			d.Verdict, d.Gate, d.Sentence = Hold, cgate, chold
			decisions[i] = d
			continue
		}
		trunk := PlanLeg(a, l.Leg)
		operator := !a.Reevaluation
		if trunk.Need != 0 {
			return ActPlan{Need: trunk.Need, NeedLeg: i}
		}
		d.Trunk, d.Logs = trunk, trunk.Logs
		switch trunk.Verdict {
		case Go:
			d.Verdict = Go
		case Skip:
			d.Verdict, d.Gate = Skip, G1
		case Refuse:
			if !operator {
				holdForTheTrunk(trunk, &d)
				break
			}
			return ActPlan{Purpose: purpose, NeedLeg: -1, Refusal: trunk.Refusal, Gate: trunk.Gate, Logs: trunk.Logs}
		}
		decisions[i] = d
	}

	holdForThePress(a, legs, decisions)
	if need := gatesOnThePoint(a, f, legs, decisions); need != nil {
		return *need
	}
	liftDependencies(f, legs, decisions)
	pressCountsNotApplied(legs, decisions)

	plan.Decisions = commitOrder(f, decisions)
	return plan
}

// leaveAsItIs decides in d, before the other gates, a leg this act does not
// touch: in a sweep, one of a press whose cancel is sent (G10); in a person's
// press, a covered one a person has released already, whose release has not gone
// (G11).
func leaveAsItIs(a Act, purpose Purpose, explicit bool, legs []ActLeg, l ActLeg, d *Decision) bool {
	switch {
	case a.Origin == OriginChangeoverSweep && cancelSentIn(legs, l.Press):
		d.Verdict, d.Gate = Out, G10
	case !a.Reevaluation && l.Leg.Kept != "" && l.Leg.ReadErr == nil && covered(a, purpose, explicit, l):
		d.Verdict, d.Gate, d.Sentence = Kept, G11, l.Leg.Kept
	default:
		return false
	}
	return true
}

// holdForTheTrunk is a re-evaluation of a leg its own gates refuse: it holds and
// says why. A pull its release does not offer (G9) is mended by no wait: the
// press is dropped with it, and RELEASE is offered again.
// PIN: TestRelease_AKeptPullTheReleaseNoLongerOffersIsRefused
func holdForTheTrunk(trunk LegPlan, d *Decision) {
	d.Verdict, d.Gate, d.Sentence = Hold, trunk.Gate, trunk.Refusal.Error()
	if trunk.Gate == G9 {
		d.DropIntent, d.Sentence = true, "RELEASE refused: "+ErrPullsNoParts.Error()
	}
}

// endingGate is G10: a leg of the act is being ended. It answers the gate, the
// press's refusal and a re-evaluation's hold; "" and nil when none is. The
// changeover that could not be read is G4, never read as "not cancelling" or
// "nothing old". A sweep covers many presses, so one's cancel sent does not
// refuse it (cancelSentIn).
func endingGate(a Act, f ActFacts, legs []ActLeg) (gate string, refusal error, hold string) {
	switch {
	case f.ChangeoverErr != nil:
		err := fmt.Errorf("could not read whether the changeover is ending this order (%w)", f.ChangeoverErr)
		return G4, err, err.Error()
	case f.Cancelling:
		return G10, ErrChangeoverCancelling, cancellingHold
	case f.OldAt != "":
		return G10, OldOrderAt(f.OldAt), oldOrderHold
	case a.Origin != OriginChangeoverSweep && slices.ContainsFunc(legs, func(l ActLeg) bool { return l.Leg.CancelSent }):
		return G10, ErrCancelSent, cancelSentHold
	}
	return "", nil, ""
}

// cancelSentIn reports whether a leg of press has its own cancel out.
func cancelSentIn(legs []ActLeg, press string) bool {
	return slices.ContainsFunc(legs, func(l ActLeg) bool { return l.Press == press && l.Leg.CancelSent })
}

// holdForThePress is G1's remembering: a leg not yet moving, whose partner on
// the same press goes on this act or by an earlier press (Kept), holds, and a
// re-evaluation keeps holding it while it is not releasable. A pair's leg at a
// wait Core releases is remembered the same way, and stays out (G2) when nothing
// of its press goes.
// The held intent goes on the node's first re-plan once the leg is moving:
// Core posts the blocks past the station wait to its order, so the robot goes
// to its wait and drives in.
// PIN: TestScenario_TwoRobotSupplyDiggingAtThePress_GoesOnThatPress (integration)
func holdForThePress(a Act, legs []ActLeg, decisions []Decision) {
	pressGoes := map[string]bool{}
	for i, d := range decisions {
		if (d.Verdict == Go || d.Verdict == Kept) && legs[i].Press != "" {
			pressGoes[legs[i].Press] = true
		}
	}
	for i := range decisions {
		d := &decisions[i]
		if d.Verdict != Skip || d.Trunk.Skip != SkipNotReleasable {
			continue
		}
		switch {
		case pressGoes[legs[i].Press] || a.Reevaluation:
			d.Verdict = Hold
			d.Sentence = "its robot goes to its wait and drives in by itself"
		case legs[i].Point.CoreHeld:
			d.Verdict = Out
		}
	}
}

// gatesOnThePoint asks Core's point and the curtain on it: G3 (no point) and
// G6 (a curtained node on it) for every leg that would go. It returns the
// fact group still to load, or nil.
func gatesOnThePoint(a Act, f ActFacts, legs []ActLeg, decisions []Decision) *ActPlan {
	if !f.Loaded.Has(NeedPoint) && anyGoOrHold(decisions) {
		return &ActPlan{Need: NeedPoint, NeedLeg: -1}
	}
	for i := range decisions {
		d := &decisions[i]
		if d.Verdict != Go {
			continue
		}
		switch {
		case f.PointRefused != nil && !a.Reevaluation:
			return &ActPlan{NeedLeg: -1, Gate: G3, Refusal: f.PointRefused}
		case f.PointRefused != nil:
			d.Verdict, d.Gate, d.Sentence = Hold, G3, f.PointRefused.Error()
			continue
		case f.PointErr != nil:
			d.Verdict, d.Gate = Hold, G3
			d.Sentence = "waiting for Core"
			continue
		}
		if !legs[i].Leg.Loaded.Has(NeedCurtain) {
			return &ActPlan{Need: NeedCurtain, NeedLeg: i}
		}
		if c := legs[i].Leg.Curtain; c != nil {
			d.Verdict, d.Gate = Hold, G6
			d.Sentence = curtainHoldSentence(c)
			// A system-created hold has no press to remember. It is dropped,
			// and the panel asks for one in the curtain's own words.
			if in := legs[i].Leg.Intent; a.Reevaluation && in != nil && in.System {
				d.DropIntent = true
				d.Sentence = c.Error()
			}
			d.Logs = append(d.Logs, Log{SinkRelease, fmt.Sprintf("order=%d disposition=%q - curtain held the release: %v",
				legs[i].Leg.OrderID, legs[i].Leg.Mode, c)})
		}
	}
	return nil
}

// covered is the act's scope. An act that names its purpose covers a leg at,
// or heading to, a wait carrying it. An act that does not (the board's single
// button) takes its purpose from the legs at a wait or not yet released past
// one, and covers only those: a leg released past a wait and driving to a
// later one is covered only by an act naming that wait's purpose, not by a
// second press of the first. A re-evaluation covers a leg at its intent's wait
// (Intent.standsAt).
// PIN: TestPlanGolden ("the intent's wait number now carries another decision")
func covered(a Act, purpose Purpose, explicit bool, l ActLeg) bool {
	if protocol.IsTerminal(l.Leg.Status) {
		return false
	}
	if a.Reevaluation {
		return l.Leg.Intent.standsAt(l.Point)
	}
	if l.Point.NoWaits {
		// A plan with no station wait: the station's own doors cover it as they
		// always did; a changeover's no-wait leg (a relay's stage leg, a
		// per-position fan-out) has nothing a release lets go.
		return a.Origin == OriginStationOrder || a.Origin == OriginStationPair
	}
	if !l.Point.HasWait {
		// Released past its last station wait: nothing an act can release.
		return false
	}
	if l.Point.Purpose == "" {
		// A wait written before purposes (an order in flight at the upgrade):
		// nothing to scope it by, so the act covers it as the doors always did.
		return explicit || nominates(l)
	}
	if !explicit && !nominates(l) {
		return false
	}
	return purpose != "" && l.Point.Purpose == purpose
}

// releasedPastLastWait reports a leg driving on after the release of its last
// station wait.
func releasedPastLastWait(p StaticPoint) bool {
	return p.Driving && !p.HasWait && !p.NoWaits
}

// nominates reports whether a leg can give a purposeless act its purpose: it
// is at a station wait, or has not yet been released past one.
func nominates(l ActLeg) bool {
	return l.Point.AtWait || (l.Point.Ordinal == 0 && l.Point.HasWait)
}

// inferredPurpose is the earliest decision, in the cell's order, among the
// waits the act's legs stand at or (never released) are heading to.
func inferredPurpose(legs []ActLeg) Purpose {
	present := map[Purpose]bool{}
	for _, l := range legs {
		if l.Leg.ReadErr == nil && !protocol.IsTerminal(l.Leg.Status) && l.Point.HasWait && nominates(l) && l.Point.Purpose != "" {
			present[l.Point.Purpose] = true
		}
	}
	for _, p := range purposeOrder {
		if present[p] {
			return p
		}
	}
	return ""
}

func anyGoOrHold(ds []Decision) bool {
	for _, d := range ds {
		if d.Verdict == Go {
			return true
		}
	}
	return false
}

// curtainHoldSentence is a curtain hold's sentence: the press is remembered
// and the robot goes when the curtain clears.
func curtainHoldSentence(err error) string {
	if held, ok := err.(*CurtainHeldError); ok && held.Node != "" &&
		strings.HasPrefix(held.Sentence, "Release the light curtain") {
		return fmt.Sprintf("Release the light curtain at %s: the robot goes when it clears.", held.Node)
	}
	return err.Error()
}

// pressCountsNotApplied: a press that stated a count (Leg.PressCount) applies
// it on the leg that takes it, a going leg whose own disposition states it
// and whose offer takes it (a produce leg's disposition is the produce arm's).
// When no going leg of the press takes it (the leg handed it is not
// releasable, or the act handed it to none), every going leg of the press
// that resets a lineside count records it as not applied (CountNotApplied),
// so it is never dropped in silence.
func pressCountsNotApplied(legs []ActLeg, ds []Decision) {
	taken, stated := map[string]bool{}, map[string]bool{}
	for i, d := range ds {
		l := legs[i].Leg
		stated[legs[i].Press] = stated[legs[i].Press] || l.PressCount
		if d.Verdict == Go && (d.Trunk.Arm == ArmProduce || (legStatesCount(l) && d.Trunk.CountNotApplied == "")) {
			taken[legs[i].Press] = true
		}
	}
	for i := range ds {
		d, press := &ds[i], legs[i].Press
		if !stated[press] || taken[press] || d.Verdict != Go || d.Trunk.CountNotApplied != "" ||
			(d.Trunk.Arm != ArmLineside && d.Trunk.Arm != ArmDrop) {
			continue
		}
		d.Trunk = withNote(legs[i].Leg, d.Trunk, countNotApplied)
		d.Logs = d.Trunk.Logs
	}
}

// liftDependencies is G7: a leg that would go, whose next
// segment sets a bin down on a node its sibling must lift from first, goes
// only when the lifter goes in this act and Core says they co-release. A
// held lifter holds its placer, and a placer's co-release partner that is not
// going holds too, so the rule runs to a fixed point.
func liftDependencies(f ActFacts, legs []ActLeg, ds []Decision) {
	byOrder := map[int64]int{}
	for i, l := range legs {
		byOrder[l.Leg.OrderID] = i
	}
	for changed := true; changed; {
		changed = false
		for i := range ds {
			d := &ds[i]
			if d.Verdict != Go || f.PointErr != nil {
				continue
			}
			pt := f.Points[d.OrderID]
			for _, dep := range pt.AwaitsLift {
				j, inAct := byOrder[dep.Lifter]
				if inAct && ds[j].Verdict == Go && dep.CoRelease {
					continue
				}
				d.Verdict, d.Gate = Hold, G7
				d.Sentence = fmt.Sprintf("waiting for the bin on %s to be lifted", dep.Node)
				changed = true
				break
			}
		}
	}
}

// waitsOn reports whether placer's point waits on lifter.
func waitsOn(f ActFacts, placer, lifter int64) bool {
	for _, dep := range f.Points[placer].AwaitsLift {
		if dep.Lifter == lifter {
			return true
		}
	}
	return false
}

// commitOrder puts lifters first: a leg another going leg waits on goes
// before it. A two-way dependency (each lifts what the other sets down, the
// unflipped press-index pair) keeps the act's own order, the step-derived
// evac first.
func commitOrder(f ActFacts, ds []Decision) []Decision {
	out := make([]Decision, 0, len(ds))
	placed := map[int]bool{}
	var visit func(i int)
	visit = func(i int) {
		if placed[i] {
			return
		}
		placed[i] = true
		for _, dep := range f.Points[ds[i].OrderID].AwaitsLift {
			for j := range ds {
				if ds[j].OrderID == dep.Lifter && !placed[j] && !waitsOn(f, dep.Lifter, ds[i].OrderID) {
					visit(j)
				}
			}
		}
		out = append(out, ds[i])
	}
	for i := range ds {
		visit(i)
	}
	return out
}
