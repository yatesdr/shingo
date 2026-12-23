// Package release decides the Edge's releases with no I/O of its own: a
// door's act (Origin) is planned over the facts a loader reads on request
// (Need), and every verdict is a row of the gate table (Gates) deciding,
// which the Plan functions apply. Adding a gate is one row here, its
// facts in the snapshot, its read in the loader and its matrix cells:
// TestEveryGateHasAMatrixRow (engine) fails until a cell exercises the row.
// The act's gates read Core's point (releasePoints) and hold with an intent
// rather than refuse: G1 for a leg not yet at its wait whose partner goes, G3
// with no point, G6 on a live curtain, G7 on a lift dependency.
// PIN: TestReleaseIsPure
package release

import "errors"

// Gate ids.
const (
	G1  = "G1"  // heading to the right wait
	G2  = "G2"  // the wait's owner
	G3  = "G3"  // the point fresh
	G4  = "G4"  // configuration readable
	G5  = "G5"  // the line's pull (sequential A/B)
	G6  = "G6"  // the light curtain
	G7  = "G7"  // the lift dependency
	G8  = "G8"  // one robot per bin
	G9  = "G9"  // a pull the release does not offer (g9Name)
	G10 = "G10" // a changeover being cancelled
)

// g9Name is G9's row name, and the opening of its refusal.
const g9Name = "this release pulls no parts"

// ErrPullsNoParts is G9's refusal, the one spelling of its sentence, true
// wherever a pull is refused: at every release of a changeover's leg
// whatever the release lifts, and at a produce release. PlanLeg wraps it
// with the parts the pull would have booked, a door returns it and the
// station's toast shows its text as sent (writeError), and a reader asks
// errors.Is, never the words.
// PIN: TestPlanGolden
var ErrPullsNoParts = errors.New(g9Name + ": release without PULL PARTS")

// ErrChangeoverCancelling is G10's refusal: a press at a position a changeover
// being cancelled changes (PlanAct), or of that changeover's own release
// (PlanChangeover). Its legs are Core's to end or send home. A refused press
// records nothing, so nothing of it goes when the cancel ends.
// PIN: TestChangeoverCancel_NoReleaseAtAPositionItChanges, TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow
var ErrChangeoverCancelling = errors.New("the changeover is being cancelled, so nothing is released where it changes the line")

// cancellingHold is G10's hold of a re-evaluated intent, a press made before
// the cancel: the node's next wake once the cancel ends plans it again.
const cancellingHold = "waiting for the changeover's cancel to end"

// Gate is one row of the table.
type Gate struct {
	ID   string
	Name string
	// Applies says which legs and doors the row is asked of.
	Applies string
	// AtAct is what it answers at an act; Verdicts are the outcome classes
	// the release matrix prints for it.
	AtAct    string
	Verdicts []string
}

// Gates is the table, in id order. Each stage evaluates the rows that apply
// to it in the order its plan function states.
var Gates = []Gate{
	{G1, "heading to the right wait",
		"every leg in scope",
		"go when staged at the act's station wait or still driving to it; not yet moving: the per-order click refuses with Core's reason, a leg whose partner on the same press goes holds (remembered), any other is pending",
		[]string{"refuse:not-releasable", "hold:wait"}},
	{G2, "the wait's owner",
		"every leg",
		"a leg staged at a wait Core releases (a lane wait) is Core's: the per-order click refuses in Core's words, the pair's press holds it for its next station wait when another leg of the press goes (remembered), and any other act leaves it out",
		[]string{"out:lane-wait", "hold:lane-wait"}},
	{G3, "the point fresh",
		"every leg that could go",
		"Core's point for the act could not be read: hold, waiting for Core (wake: Core reachable, the floor)",
		[]string{"hold:core"}},
	{G4, "configuration readable",
		"every leg and door",
		"an order, node, runtime, claim, pair, steps or ledger that cannot be read, or a node with no claim, mode or destination to act on, refuses (fail closed)",
		[]string{"refuse:no-claim", "refuse:unclassifiable", "refuse:no-pair"}},
	{G5, "the line's pull",
		"a sequential A/B position the line feeds from",
		"the release moves the line to the partner first; an unreadable pull state, or a partner whose parts would land on a carrier still bound there, refuses; a plant-wide sweep declines a pulled position and names it",
		[]string{"refuse:pull", "refuse:outgoing-carrier"}},
	{G6, "the light curtain",
		"every curtained node the leg's next segment picks up or drops at (Core's point)",
		"not safe holds: the press is remembered, the panel says release the light curtain, the robot goes when it clears (Q8)",
		[]string{"hold:curtain", "refuse:curtain"}},
	{G7, "the lift dependency",
		"a leg with AwaitsLift on Core's point",
		"holds unless its lifter goes in this act and Core says they co-release (SHAPE §3.4); wake: the lifter's BinPickedUp, the lifter terminal, the floor",
		[]string{"hold:lift"}},
	{G8, "one robot per bin",
		"the Material page's release (a creation)",
		"refuses while the move an earlier tap created for the bin is still live",
		[]string{"refuse:in-flight"}},
	{G9, g9Name,
		"a pull on a release whose offer (OfferFor) makes none: every release of a leg an active changeover's task names (any situation but unchanged), under either pointer, on every swap type and at every door, and a produce release, which offers no pull (no page sends one); a press that sends a leg no disposition of its own (the pair's supply, the changeover act's legs that carry no count) is asked with the press's pull",
		"a press that books parts to the bench refuses, whatever the release lifts: a bench pile drains only until the cutover, which strands what is left of it then, counted by nothing after; offer facts that cannot be read refuse the press (G4)",
		[]string{"refuse:pulls-no-parts"}},
	{G10, "a changeover being cancelled",
		"every leg of an act at a position an open changeover being cancelled changes (its task in any situation but unchanged), at every door; the changeover's own release (doors 5 and 6) whole",
		"a press refuses, recording nothing (ErrChangeoverCancelling); a re-evaluated intent holds until the cancel ends; a changeover row that cannot be read refuses the press (G4)",
		[]string{"refuse:cancelling", "hold:cancelling"}},
}
