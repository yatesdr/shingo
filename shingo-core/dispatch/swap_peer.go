package dispatch

import (
	"fmt"
	"log"
	"strings"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/orders"
)

// Swap-leg terminal-kind tags the engine wiring passes to HandleSwapPeerTerminal
// so the handler can tell a genuine death (fail/cancel) from a moot skip.
const (
	SwapTerminalFailed    = "failed"
	SwapTerminalCancelled = "cancelled"
	SwapTerminalSkipped   = "skipped"
	// SwapTerminalAbandoned is a supply cancel where the operator explicitly
	// accepted the half-swap (protocol.CancelReasonAcceptHalfSwap, which only
	// an Edge from before that button was removed sends). It is a
	// DISTINCT kind rather than a flag on Cancelled because the two arms have
	// opposite post-conditions — Cancelled cancels the partner fail-closed,
	// Abandoned deliberately leaves it flying — and overloading one constant
	// with both would force a suppression boolean through this handler, which
	// is exactly the two-definitions drift the constants exist to prevent.
	SwapTerminalAbandoned = "abandoned"
)

// HandleSwapPeerTerminal reacts to a two-robot swap leg reaching a terminal
// state, so a half-completed swap does not strand the line (the evac pulled
// the resident, no replacement coming) or collide two bins on it (a supply
// dropping onto an uncleared line); it covers what the pair rule cannot once
// both legs are in flight. The peer is the sibling link's
// (sibling_order_uuid). terminalKind is the dead leg's terminal
// (SwapTerminal*). It re-checks the peer is live, acts once (a cancel or a
// surface, never a re-creation), and ends it only through
// LifecycleService.CancelOrder, a compare-and-swap on "still live".
// PIN: TestHandover_ACancelQueuedBehindTheYesStopsTheFleetJob
func (d *Dispatcher) HandleSwapPeerTerminal(deadOrderID int64, terminalKind string) {
	dead, err := d.db.GetOrder(deadOrderID)
	if err != nil || dead == nil {
		return
	}
	sibUUID, err := d.db.OrderSiblingUUID(deadOrderID)
	if err != nil || sibUUID == "" {
		return // not a two-robot swap leg
	}
	peer, err := d.db.GetOrderByUUID(sibUUID)
	if err != nil || peer == nil {
		return
	}

	// legTakesLineBin reads the role off the steps: the evac lifts the line's bin
	// and puts none back. Geometry (DeliveryNode != ProcessNode) misreads a
	// 3-position press-index R2, which ends away from the line while supplying it.
	// Unreadable steps take the supply's branch, which resolves the peer.
	// PIN: TestSwapPeerTerminal_PressIndexR2Skipped_CancelsEvac
	steps, ok := decodeSteps(dead.StepsJSON)
	if !ok {
		log.Printf("dispatch: swap peer-terminal for order %d — cannot read steps; treating as supply (resolve the peer) rather than risk a silent moot-evac no-op", dead.ID)
	}
	deadIsEvac := ok && legTakesLineBin(steps, dead.ProcessNode)

	// Accept-half-swap: the operator explicitly chose to let the committed
	// partner finish. Record it loudly; touch NOTHING. The fail-closed peer
	// cancel below is the default for every other terminal kind.
	if terminalKind == SwapTerminalAbandoned {
		d.db.AppendAudit("order", peer.ID, "swap_half_accepted", "",
			fmt.Sprintf("supply (order %d) abandoned by operator accepting the half-swap; partner left to complete", dead.ID), "system")
		log.Printf("dispatch: swap supply %d abandoned (accept-half-swap) — partner %d left to complete", dead.ID, peer.ID)
		return
	}

	// A moot skip is not a death: a skipped evac found no bin to clear, so the
	// supply is what puts a carrier back, and killing it would leave the line
	// empty for the level keeper to re-ask one cycle later. Every other terminal
	// on either side is a death. PIN: TestSwapPeerTerminal_EvacSkipped_LeavesSupply
	if deadIsEvac && terminalKind == SwapTerminalSkipped {
		return
	}

	// A home clear's trade leg whose drop is already appended finishes: Core
	// appended it only once the other bin left, so neither hazard can happen. No
	// Edge-authored leg carries a stored vacate wait (holdsAfterLift).
	if !protocol.IsTerminal(peer.Status) && peer.WaitIndex > 0 && holdsAfterLift(peer) {
		log.Printf("dispatch: trade leg %d %s; its partner %d keeps going — its drop was appended once the other bin had left",
			dead.ID, terminalKind, peer.ID)
		d.db.AppendAudit("order", peer.ID, "trade_leg_kept", "",
			fmt.Sprintf("partner order %d ended %s after this leg's drop was appended; this leg finishes", dead.ID, terminalKind), "system")
		return
	}

	// The death rule, whole: a leg that goes terminal takes its sibling with it
	// while the sibling is still the process's (resolveSwapPeer). One action
	// whichever leg died; the role chooses only the sentence:
	//
	//	dead evac    the resident it never lifted is still on the line, and the
	//	             supply would drop a second bin onto it.
	//	dead supply  no replacement is coming, and the evac would lift the
	//	             line's bin with nothing behind it (a skipped supply is a
	//	             lost replacement just as much as a failed one).
	//
	// PIN: TestSwapPeerTerminal_SupplyFails_CancelsLiveEvac
	hazard := "cancelling evac so it cannot strand the line"
	role := "supply"
	if deadIsEvac {
		hazard = "cancelling supply so it cannot drop onto an un-cleared line"
		role = "evac"
	}
	why := deadLegWhy(dead)
	reason := fmt.Sprintf("coordinated swap %s (order %d) %s%s; %s", role, dead.ID, terminalKind, why, hazard)
	if holdsAfterLift(dead) {
		// A home clear's trade leg: the same action, its own sentence — there is
		// no line, and the partner's drop waits on a lift that will not come.
		reason = fmt.Sprintf("the other leg of this trade (order %d) %s%s; cancelling this one, whose drop waits on that leg's lift",
			dead.ID, terminalKind, why)
	}
	d.resolveSwapPeer(peer, dead, reason)
}

// deadLegWhy is the dead leg's own terminal reason, in parentheses, for the
// partner's sentence, or "" when the dead leg's row carries none: the partner
// is the leg an operator opens, and the cause sits on the dead leg's row. The
// dead leg is re-read after its terminal write commits, so ErrorDetail is the
// reason that write stored. A fleet stop's "fleet order stopped — " is dropped
// when the fleet's words follow it. The sentence still opens "coordinated
// swap " (domain's coreCancelPrefixes keys rows on it) and the row is coded
// peer_terminal, so the parentheses classify nothing. PIN: TestDeadLegWhy
func deadLegWhy(dead *orders.Order) string {
	why := dead.ErrorDetail
	if rest, ok := strings.CutPrefix(why, domain.FleetStopDetail+" — "); ok && rest != "" {
		why = rest
	}
	if why == "" {
		return ""
	}
	return " (" + why + ")"
}

// resolveSwapPeer acts on the peer of a dead swap leg by what the peer still
// has to do at the process, for every swap. A live peer still the process's
// (stillTheProcesss) is cancelled with reason. A peer whose bin is set down
// (TripSetDown, or confirmed) has done its half: the half-swap is surfaced and
// a live one is left to its confirm. A live peer that has departed (an evac
// carrying the line's bin away, a leg Core sent home) finishes. A peer that
// also ended is a clean double-abort. Statements: one trip read, and one
// positions read for a live peer not set down.
// PIN: TestStillTheProcesss, TestSwapPeerTerminal_EvacDies_ASupplyThatSetItsBinDownIsSurfaced
func (d *Dispatcher) resolveSwapPeer(peer, dead *orders.Order, reason string) {
	setDown := peer.Status == protocol.StatusConfirmed
	process := !protocol.IsTerminal(peer.Status)
	if process {
		trips, err := d.db.OrderTrips([]*orders.Order{peer})
		if err != nil {
			// Unreadable is not set down: the peer is cancelled, as every live
			// peer was before the question was asked.
			log.Printf("dispatch: swap peer %d of dead leg %d: %v (cancelling it)", peer.ID, dead.ID, err)
		}
		setDown = err == nil && trips[peer.ID] == domain.TripSetDown
		process = !setDown && (err != nil || d.stillTheProcesss(peer))
	}
	switch {
	case process:
		// TermPeerTerminal codes this cascade ("a swap sibling died and this leg was
		// unwound with it"); it is in ClassifyTermCode's deliberate bucket, so coding
		// it moves nothing and keeps the cascade distinct from a person's cancel.
		d.lifecycle.CancelOrder(peer, peer.Requester(), reason,
			CancelCause{Code: protocol.TermPeerTerminal})
		return
	case setDown:
	case protocol.IsTerminal(peer.Status):
		return
	default:
		// Departed and live: it carries its bin away from the line, or goes
		// home, and finishes. Nothing at the line waits on it.
		log.Printf("dispatch: swap peer %d keeps going: it has departed the line (sibling %d ended %s%s)",
			peer.ID, dead.ID, dead.Status, deadLegWhy(dead))
		d.db.AppendAudit("order", peer.ID, "swap_partner_departed", "",
			fmt.Sprintf("sibling %d ended %s%s after this leg had departed the line; it finishes", dead.ID, dead.Status, deadLegWhy(dead)), "system")
		return
	}
	// The peer has set its bin down, so the half-swap happened with its sibling
	// now dead: surface it so the operator checks the line (reason says this leg
	// is cancelled, so it is not written here). No replacement supply is
	// re-created: re-issue is operator-driven, and an auto re-create can spin
	// against an empty supermarket.
	log.Printf("dispatch: two-robot swap HALF-COMPLETED — order %d had set its bin down (%s) when sibling %d ended %s%s; "+
		"the line needs an operator to check it", peer.ID, peer.Status, dead.ID, dead.Status, deadLegWhy(dead))
	d.db.AppendAudit("order", peer.ID, "swap_half_completed", "",
		fmt.Sprintf("sibling %d ended %s%s after this leg had set its bin down", dead.ID, dead.Status, deadLegWhy(dead)), "system")
}

// stillTheProcesss reports whether a live swap leg is still the process's: a
// step it has still to run (its stored plan from steps_done) sets a bin on, or
// lifts one from, its process node or a position paired with it
// (protocol.Departed; store.DB.PairedPositions). An unreadable plan or
// positions, or a leg with no process node, answers true: the leg is
// cancelled, as every live partner not set down was before the rule read
// the rest. PIN: TestStillTheProcesss
func (d *Dispatcher) stillTheProcesss(o *orders.Order) bool {
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok || o.ProcessNode == "" {
		return true
	}
	nodes, err := d.db.PairedPositions(o.ProcessNode)
	if err != nil {
		log.Printf("dispatch: swap peer %d: positions paired with %s: %v (reading it as the process's)", o.ID, o.ProcessNode, err)
		return true
	}
	return !protocol.Departed(restOf(steps, o.StepsDone), nodes...)
}

// restOf is a stored plan's steps still to run, from done (steps_done), as the
// wire's steps, the shape protocol.Departed reads (stillTheProcesss).
func restOf(steps []resolvedStep, done int) []protocol.ComplexOrderStep {
	done = min(max(done, 0), len(steps))
	rest := make([]protocol.ComplexOrderStep, 0, len(steps)-done)
	for _, s := range steps[done:] {
		rest = append(rest, protocol.ComplexOrderStep{Action: s.Action, Node: s.Node})
	}
	return rest
}

// swapTerminalKind maps a terminal order status to the SwapTerminal* kind
// HandleSwapPeerTerminal expects, or "" when the status is not a swap-relevant
// terminal — the surviving-side race check skips the unwind for a non-terminal
// or unmapped sibling.
func swapTerminalKind(status protocol.Status) string {
	switch status {
	case StatusSkipped:
		return SwapTerminalSkipped
	case StatusFailed:
		return SwapTerminalFailed
	case StatusCancelled:
		return SwapTerminalCancelled
	default:
		return ""
	}
}
