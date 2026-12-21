package orders

import (
	"fmt"
	"log"
	"strings"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/release"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
)

// keeper_hold.go — what an order's end holds at its position: the keeper the
// order was for (Manager.KeeperOf), by who or what ended it. A person's cancel
// holds it until a person restarts it. A failure, a skipped keep-staged refill
// and Core's own cancel hold it for a retry (domain.KeeperRetry); Core giving
// up on an order that waited holds it idle. Core's word on who cancelled
// (order.cancelled, settleCancelHold) then moves a retry its cancel wrote to a
// person's hold, or ends it. An order that no longer serves its position (its
// departed stamp, or Core's changeover act sending it home) holds nothing. The
// Edge's own cancels hold nothing here.

// coreCancelHold is the hold a cancel Core sends, unasked, writes at the
// order's position: idle when Core gave up on an order that waited too long
// (its reason opens protocol.CancelReasonAbandonedPrefix), a retry for any
// other, which Core's word on who cancelled may settle (settleCancelHold).
//
// AN ABANDONED SWAP ARRIVES AS TWO CANCELS. Core cancels the leg that waited
// ("abandoned: ...") and then, in the same call stack, its partner, which is
// a retry by its words. The write's rank (processes.HoldKeeper) keeps the
// retry from stepping the idle hold down, whichever arrives first.
// PIN: TestCoreCancel_AnAbandonedSwapEndsOff
func coreCancelHold(orderID int64, reason string) (domain.KeeperHold, string) {
	if strings.HasPrefix(reason, protocol.CancelReasonAbandonedPrefix) {
		return domain.HoldIdle, fmt.Sprintf("Core gave up waiting on order %d (%s)", orderID, reason)
	}
	return domain.HoldRetry, fmt.Sprintf("Core cancelled order %d (%s)", orderID, reason)
}

// keeperOf is the keeper the order was for (KeeperOf), auto-reorder when the
// engine has not wired it.
func (m *Manager) keeperOf(order *orders.Order) domain.Keeper {
	if m.KeeperOf == nil {
		return domain.KeeperAutoReorder
	}
	return m.KeeperOf(order)
}

// holdKeeperAt holds the keeper the order was for at its position (held, at
// the engine's clock, by and why in the board's words), unless the row holds a
// higher kind. An order with no position, or one that no longer serves it
// (departed, or sent home by Core's changeover act: release.SentHomeIn),
// holds nothing. A write that fails is logged and the reply goes on: the
// order's own status is what the reply is about, and a missed hold costs one
// re-ask.
// PIN: TestCoreWord_CoresEndToastsAndHoldsOnceAtTheLiveToTerminalEdge
func (m *Manager) holdKeeperAt(order *orders.Order, held domain.KeeperHold, by, why string) {
	if order.ProcessNodeID == nil || order.Departed || release.SentHomeIn(order.ReleaseFacts) {
		return
	}
	k := m.keeperOf(order)
	wrote, err := processes.HoldKeeper(m.db.DB, *order.ProcessNodeID, processes.KeeperHoldRow{
		Keeper: k, Held: held, At: clock.Now(), By: by, Why: why, OrderID: order.ID})
	switch {
	case err != nil:
		log.Printf("orders: %s hold for order %d: %v", k, order.ID, err)
	case wrote:
		log.Printf("orders: %s held (%s) at node %d by %s: %s", k, held, *order.ProcessNodeID, by, why)
	}
}

// holdPersonAt is a person's cancel of the order, ended: who is the person,
// "" when the door does not know.
func (m *Manager) holdPersonAt(order *orders.Order, who string) {
	if who == "" {
		who = "a person"
	}
	m.holdKeeperAt(order, domain.HoldPerson, who, fmt.Sprintf("cancelled order %d", order.ID))
}

// holdFailedAt is a failure of the order: a retry. A take-home Core refused
// holds nothing (refusedTakeHome).
func (m *Manager) holdFailedAt(order *orders.Order, detail string) {
	if refusedTakeHome(order) {
		return
	}
	m.holdKeeperAt(order, domain.HoldRetry, domain.KeeperByCore, fmt.Sprintf("order %d failed (%s)", order.ID, detail))
}

// holdSkippedAt is Core skipping the order: a retry for a keep-staged refill
// or return, so the keeper does not re-ask a minute later; nothing for
// auto-reorder, whose next ask is the level's, nor for a refused take-home.
func (m *Manager) holdSkippedAt(order *orders.Order, detail string) {
	if m.keeperOf(order) != domain.KeeperKeepStaged || refusedTakeHome(order) {
		return
	}
	m.holdKeeperAt(order, domain.HoldRetry, domain.KeeperByCore, fmt.Sprintf("order %d was skipped (%s)", order.ID, detail))
}

// settleCancelHold is Core's word on who cancelled the order (order.cancelled's
// Code and ByPerson), applied to the retry its end wrote: a person's cancel
// this station did not ask (an admin's on Core, a raw order.cancel) holds as a
// person's, why in Core's words for it; a swap partner's cancel, a
// recovery's own and a changeover's act (protocol.TermNotNeeded: the
// changeover took the position over) hold nothing. An older Core says
// neither, and the retry stands. A hold the order did not write is left
// (processes.SettleCancelHold).
// PIN: TestCoreWord_TheStationsOwnCancelIsNotCoresToast, TestCoreWord_APartnersCancelLeavesAPersonsHold
func (m *Manager) settleCancelHold(orderID int64, p *protocol.OrderCancelled) {
	held, by, why := domain.HoldNone, "", ""
	switch {
	case p.ByPerson:
		held, by, why = domain.HoldPerson, "a person", fmt.Sprintf("cancelled order %d", orderID)
		if p.Reason != "" {
			why += " (" + p.Reason + ")"
		}
	case p.Code == protocol.TermPeerTerminal, p.Code == protocol.TermOperatorCancelled, p.Code == protocol.TermNotNeeded:
	default:
		return
	}
	n, err := processes.SettleCancelHold(m.db.DB, orderID, held, by, why)
	switch {
	case err != nil:
		log.Printf("orders: settle order %d's hold (code %q, by person %v): %v", orderID, p.Code, p.ByPerson, err)
	case n > 0:
		log.Printf("orders: order %d's hold settled (code %q, by person %v) at %d row(s)", orderID, p.Code, p.ByPerson, n)
	}
}

// CancelOrderByPerson is the Orders page's cancel, the HMI cancel door: the
// one door asked by a person (AskCancel, domain.CancelByPerson), by who (the
// signed-in user, "" when none), and a person's hold on the keeper the order
// was for at its position, so nothing asks again there until a person
// restarts it. For an order whose status is Core's versioned word the hold is
// written when Core's word ends it (endHold), not at the tap: a cancel Core
// refuses leaves no hold naming a cancel that did not happen. An order ended
// here at the tap (no versioned word) is held as it ends (cancelOrder). A
// cancel the door refuses (an ended order, a delivered one: ErrDelivered)
// holds nothing.
func (m *Manager) CancelOrderByPerson(orderID int64, who string) error {
	return m.AskCancel(orderID, CancelAsk{By: domain.CancelByPerson, Who: who})
}

// refusedTakeHome reports whether the order is a take-home Core ended before
// choosing a home (CreateTakeHomeOrder): a move naming its bin whose delivery
// Core's word never filled. It holds no keeper. The keeper reads the refusal
// off this row and does not ask again for that bin (engine decideSpot), and a
// retry hold would also stop the spot's refill for ten minutes after the bin
// is moved, by hand or by the order Core named as holding it.
func refusedTakeHome(o *orders.Order) bool {
	return o.OrderType == protocol.OrderTypeMove && o.DeliveryNode == "" && o.BinID != nil
}
