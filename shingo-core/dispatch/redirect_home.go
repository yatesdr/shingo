package dispatch

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// redirect_home.go — the redirect home: a robot parked at a station wait with
// the rest of its job unsent, and a bin it set down short or carries, is sent
// home with its bins in place of what the wait was gating. Not the station's
// destination change (HandleOrderRedirect). Core writes the new rest through
// the plan-change door (repoint), sends it through the append every release
// uses (appendHeldSegment), and holds the send as it holds a station's release
// (PopRedirectHeld): the wait carries the redirect mark (plan.Step.Redirect)
// and is Core's. One re-driver asks again on the staged report and the 60 s
// floor; five minutes from the act with the fleet not holding the new rest,
// the order is cancelled and the recovery takes its bins.

// RedirectVerdict is what a redirect did with an order.
type RedirectVerdict string

const (
	// RedirectSent: the new rest is in the plan and the fleet holds it.
	RedirectSent RedirectVerdict = "sent"
	// RedirectHeld: Core holds the redirect, owing the new rest's send or the
	// fleet's answer about the rest the wait was gating.
	RedirectHeld RedirectVerdict = "held"
	// RedirectCancelled: cancelled, for the recovery to take its bins.
	RedirectCancelled RedirectVerdict = "cancelled"
	// RedirectRefused: nothing done: the order is not parked at a station wait
	// with its rest unsent, was redirected already, or another releaser holds
	// its wait.
	RedirectRefused RedirectVerdict = "refused"
)

// RedirectHome is the act: it sends a parked order's robot home with its bins,
// under the order's claim on the wait it stands at, so of a RELEASE and the
// redirect at one wait exactly one wins. cause is who asked and why, for the
// cancel the act makes where it cannot redirect. The string says what was
// done. It sets no bin on a line position; a changeover's CANCEL does
// (redirectHome). The tests' door: Core redirects through changeoverAct.
// PIN: TestRedirectHome_TheActByWhereEachBinIs
func (d *Dispatcher) RedirectHome(orderID int64, cause CancelCause) (RedirectVerdict, string) {
	return d.redirectHome(orderID, cause, false)
}

// redirectHome is RedirectHome; toLine, a changeover's CANCEL, puts a tool
// change's set-aside bin back on the line it was lifted off.
// PIN: TestChangeoverOrders_ASetAsideBinGoesBackOnTheLineOnlyAtACancel
func (d *Dispatcher) redirectHome(orderID int64, cause CancelCause, toLine bool) (RedirectVerdict, string) {
	peek, err := d.db.GetOrder(orderID)
	if err != nil || peek == nil {
		return RedirectRefused, fmt.Sprintf("order %d did not read: %v", orderID, err)
	}
	claim, err := d.claimWait(orderID, peek.WaitIndex)
	if err != nil {
		return RedirectRefused, err.Error()
	}
	defer claim.release()
	o := claim.order
	steps, ok := decodeSteps(o.StepsJSON)
	at := -1
	if ok {
		at = waitPosition(steps, o.WaitIndex)
	}
	switch {
	case at < 0 || o.Status != StatusStaged || o.VendorOrderID == "":
		return RedirectRefused, fmt.Sprintf("order %d is %s, parked at no wait of its plan", o.ID, o.Status)
	case protocol.IsCoreWaitKind(steps[at].WaitKind):
		return RedirectRefused, fmt.Sprintf("order %d is parked at Core's own %s wait", o.ID, steps[at].WaitKind)
	case slices.ContainsFunc(steps, func(s resolvedStep) bool { return s.Redirect != nil }):
		return RedirectRefused, fmt.Sprintf("order %d was redirected already", o.ID)
	}
	return d.redirectClaimed(claim, steps, at, plan.RedirectHold{At: clock.Now().UTC(), ToLine: toLine}, cause)
}

// RedirectedHome reports whether Core has redirected the order: a step of its plan
// carries the redirect mark.
func RedirectedHome(o *orders.Order) bool {
	if o == nil || !strings.Contains(o.StepsJSON, `"redirect":`) {
		return false
	}
	steps, ok := decodeSteps(o.StepsJSON)
	return ok && slices.ContainsFunc(steps, func(s resolvedStep) bool { return s.Redirect != nil })
}

// redirectClaimed is the redirect under the claim, from the act and from the
// re-driver while the new rest is not written (mark: the wait's, or the act's
// new one). The rest the wait was gating is settled against the fleet first
// (settleClaimed): held, the robot is on its way and the order is cancelled;
// no answer, the wait is marked and the next ask decides, until five minutes, and
// so when Core could not read where the bins go. Held none, the new rest is
// written with the mark (homeRest, repoint), the holds of what it dropped are let
// go, a station release Core held at the wait is handed back (supersededPress),
// and the rest is sent.
func (d *Dispatcher) redirectClaimed(claim *waitClaim, steps []resolvedStep, at int, mark plan.RedirectHold, cause CancelCause) (RedirectVerdict, string) {
	o := claim.order
	now := clock.Now().UTC()
	if mark.Supersedes == nil {
		mark.Supersedes = supersededPress(o, steps, at)
	}
	// hold marks the wait, for the re-driver to ask again: held says why, and over
	// is why the order is cancelled once it has been held five minutes.
	// PIN: TestRedirectHome_AHomeThatDoesNotReadIsAskedAgainOrCancelled
	hold := func(held, over string) (RedirectVerdict, string) {
		if now.Sub(mark.At) >= settleHandBackAfter {
			return d.cancelForRecovery(o, over, cause)
		}
		if steps[at].Redirect == nil {
			steps[at].Redirect, steps[at].Settle, steps[at].TurnHeldAt = &mark, nil, nil
			if sErr := d.storeHeldSteps(o, steps); sErr != nil {
				return RedirectRefused, sErr.Error()
			}
		}
		return RedirectHeld, held + "; Core asks again"
	}
	landed, err := d.settleClaimed(claim, "redirect", true)
	var mismatch SegmentMismatchError
	switch {
	case landed || errors.As(err, &mismatch):
		return d.cancelForRecovery(o, "the robot system already holds the rest of its job", cause)
	case err != nil:
		return hold("the robot system has not said whether it holds the rest of its job",
			"the robot system did not say within five minutes whether it holds the rest of its job")
	}
	rest, homes, why, err := d.homeRest(o, steps, at, mark.ToLine)
	switch {
	case err != nil:
		log.Printf("dispatch: order %d: where its bins go: %v", o.ID, err)
		return hold("Core could not read where its bins go", "Core could not read within five minutes where its bins go")
	case rest == nil:
		return d.cancelForRecovery(o, why, cause)
	}
	was := steps[at+1:]
	press := mark.Supersedes
	mark.Written, mark.Supersedes = true, nil
	steps[at].Redirect, steps[at].Settle, steps[at].TurnHeldAt = &mark, nil, nil
	carts := o.Carts
	out, err := d.repoint(o, steps, planRest{steps: rest}, &spliceFrom{at: at + 1})
	if err != nil {
		for _, n := range homes {
			d.giveBackSlot(n, o.ID)
		}
		if errors.Is(err, orders.ErrPlanChangeRefused) {
			return RedirectRefused, err.Error()
		}
		return d.cancelForRecovery(o, "the route home cannot be planned: "+err.Error(), cause)
	}
	d.letGoDropped(o, was, out[at+1:], carts, at)
	detail := fmt.Sprintf("the rest of its route from step %d takes its bins home: %s", at+1, why)
	log.Printf("dispatch: order %d redirected: %s", o.ID, detail)
	d.db.AppendAudit("order", o.ID, "redirected", "", detail, "system")
	if press != nil {
		d.tellHandedBack(o, *press, supersededByRedirect)
	}
	if d.sendRedirect(claim, out, now) {
		return RedirectSent, detail
	}
	return RedirectHeld, detail + "; the robot system has not taken it yet, and Core sends it again"
}

// supersededByRedirect is what the station is told of its release once Core
// sends the robot home in its place.
const supersededByRedirect = "Core is sending this robot home with its bins; the station's release no longer applies"

// supersededPress is the station's release Core holds at the wait at, for the
// hand-back: the settle mark's press, or, held for the table turn or a vacate,
// the order's station (Core kept no envelope for those). nil when the wait
// holds none.
func supersededPress(o *orders.Order, steps []resolvedStep, at int) *plan.SettleHold {
	switch {
	case steps[at].Settle != nil:
		p := *steps[at].Settle
		return &p
	case steps[at].TurnHeldAt != nil || heldVacateAfter(steps, o.WaitIndex) != nil:
		return &plan.SettleHold{Station: o.Requester()}
	}
	return nil
}

// homeRest is a redirected order's new rest, by where each bin it moved is
// (store.DB.OrderCartTrips): carried in, set down at home; carried out, its
// own steps of the rest; set down short, lifted where it stands and set down
// at home. A bin the rest was to fetch is not fetched, and one at its last
// drop stays. Home is the one chooser's (binHome, with toLine), held for the
// order (holdDrop). nil and why when it cannot be redirected: no bin moved, or one
// has no room at home (it then holds nothing). Otherwise the string names
// each bin's home and why. An error is a read that failed (ErrHomeUnread for a
// home), which is neither: it holds nothing, and is asked again.
func (d *Dispatcher) homeRest(o *orders.Order, steps []resolvedStep, at int, toLine bool) ([]resolvedStep, []*nodes.Node, string, error) {
	trips, err := d.db.OrderCartTrips([]*orders.Order{o})
	if err != nil {
		return nil, nil, "", err
	}
	var carried, lifts []resolvedStep
	var homes []*nodes.Node
	var notes []string
	refuse := func(why string, err error) ([]resolvedStep, []*nodes.Node, string, error) {
		for _, n := range homes {
			d.giveBackSlot(n, o.ID)
		}
		return nil, nil, why, err
	}
	for _, c := range trips[o.ID] {
		where := ""
		lift, planned, _ := cartTrip(o, c.BinID)
		switch c.Trip {
		case domain.TripCarried:
			goingOut, err := d.liftedOffLine(lift, o)
			if goingOut && err == nil {
				goingOut, err = d.liftedOffLine(planned, o)
				goingOut = !goingOut
			}
			if err != nil {
				return refuse("", err)
			}
			if goingOut {
				carried = append(carried, stepsOfBin(o, steps, at, c.BinID)...)
				notes = append(notes, fmt.Sprintf("bin %d keeps its path to %s (going out)", c.BinID, planned))
				continue
			}
		case domain.TripSetDownShort:
			if where = setDownAt(o, steps, at, c.BinID); where == "" {
				return refuse(fmt.Sprintf("bin %d is set down at no step of its plan", c.BinID), nil)
			}
		default:
			continue
		}
		home, note, why, err := d.holdHome(o, c.BinID, where, planned, toLine)
		switch {
		case why != "" || err != nil:
			return refuse(why, err)
		case home == nil:
			continue
		}
		if home.Name != planned {
			homes = append(homes, home)
		}
		notes = append(notes, fmt.Sprintf("bin %d to %s (%s)", c.BinID, home.Name, note))
		drop := resolvedStep{Action: protocol.ActionDropoff, Node: home.Name}
		if where == "" {
			carried = append(carried, drop)
		} else {
			lifts = append(lifts, resolvedStep{Action: protocol.ActionPickup, Node: where}, drop)
		}
	}
	if rest := append(carried, lifts...); len(rest) > 0 {
		return rest, homes, strings.Join(notes, "; "), nil
	}
	return refuse("no bin had moved: nothing to bring home", nil)
}

// holdHome is the bin's home, held for the order: nil and no refusal when it
// is already home, standing on where. One going on to its own planned drop is
// held as the plan holds it: asked again, the order's own hold would refuse it.
// An error is a read that failed.
// PIN: TestChangeoverOrders_ASetAsideBinGoesBackOnTheLineOnlyAtACancel
func (d *Dispatcher) holdHome(o *orders.Order, binID int64, where, planned string, toLine bool) (*nodes.Node, string, string, error) {
	b, err := d.db.GetBin(binID)
	switch {
	case plan.ReadFailed(err):
		return nil, "", "", err
	case err != nil || b == nil:
		return nil, "", fmt.Sprintf("Core has no bin %d", binID), nil
	}
	home, note, err := d.binHome(b, o, toLine)
	switch {
	case errors.Is(err, ErrHomeUnread):
		return nil, "", "", err
	case err != nil:
		return nil, "", fmt.Sprintf("bin %d has no room at home: %v", binID, err), nil
	case home.Name == where:
		return nil, "", "", nil
	case home.Name == planned:
		return home, note, "", nil
	}
	if err := d.holdDrop(home, o.ID); err != nil {
		return nil, "", fmt.Sprintf("bin %d has no room at home: %v", binID, err), nil
	}
	return home, note, "", nil
}

// stepsOfBin is the steps of the rest after at that move the bin: a bin
// carried out keeps its path.
func stepsOfBin(o *orders.Order, steps []resolvedStep, at int, binID int64) []resolvedStep {
	var idx []int
	for _, c := range o.Carts {
		for _, p := range []*int{c.PickStep, c.DropStep} {
			if c.BinID == binID && p != nil && *p > at && *p < len(steps) {
				idx = append(idx, *p)
			}
		}
	}
	slices.Sort(idx)
	out := make([]resolvedStep, 0, len(idx))
	for _, i := range slices.Compact(idx) {
		out = append(out, steps[i])
	}
	return out
}

// setDownAt is the node of the bin's last set-down before at, "" for none. A bin
// with none behind at whose first lift is of the plan's own bin was set down
// before the robot was sent, by a person: it stands where that lift takes it.
// PIN: TestSetDownAt_IsWhereTheBinHasBeen
func setDownAt(o *orders.Order, steps []resolvedStep, at int, binID int64) string {
	set, lift := -1, len(steps)
	for _, c := range o.Carts {
		if c.BinID != binID {
			continue
		}
		if c.DropStep != nil && *c.DropStep < at && *c.DropStep > set {
			set = *c.DropStep
		}
		if c.PickStep != nil && *c.PickStep < lift {
			lift = *c.PickStep
		}
	}
	switch {
	case set >= 0 && set < len(steps):
		return steps[set].Node
	case set < 0 && lift >= 0 && lift < len(steps) && steps[lift].Takes == protocol.TakesOwn:
		return steps[lift].Node
	}
	return ""
}

// letGoDropped lets go what the replaced rest (was) held that the new one
// (now) does not: the hold on each drop no longer in the plan, and the claim
// on each bin no longer fetched (one carts, as read before the write, lifts
// only after at; a row from before the rows were kept is not let go).
func (d *Dispatcher) letGoDropped(o *orders.Order, was, now []resolvedStep, carts []domain.Cart, at int) {
	for _, s := range was {
		if s.Action != protocol.ActionDropoff || s.Node == "" ||
			slices.ContainsFunc(now, func(n resolvedStep) bool { return n.Node == s.Node }) {
			continue
		}
		if n, err := d.db.GetNodeByDotName(s.Node); err == nil && n != nil {
			d.giveBackSlot(n, o.ID)
		}
	}
	lifted := map[int64]bool{}
	for _, c := range carts {
		lifted[c.BinID] = lifted[c.BinID] || c.PickStep == nil || *c.PickStep < at
	}
	for bin, kept := range lifted {
		if kept {
			continue
		}
		if err := d.db.ReleaseClaimForBin(bin, o.ID); err != nil {
			log.Printf("dispatch: order %d redirected: let go of bin %d, no longer fetched: %v", o.ID, bin, err)
		}
	}
}

// sendRedirect sends the rest after the order's wait, as the held release's
// resend does (appendHeldSegment): taken, the robot is bound for its next
// wait; not, the call is the last that failed (stampAsked). True when the
// fleet has it.
func (d *Dispatcher) sendRedirect(claim *waitClaim, steps []resolvedStep, now time.Time) bool {
	o := claim.order
	blocks, more := d.owedBlocks(o)
	if d.appendHeldSegment(claim, steps, "redirect") {
		d.expectNextWait(o, blocks, more)
		return true
	}
	d.stampAsked(o, now)
	return false
}

// cancelForRecovery cancels an order the redirect does not send home, through
// the cancel door (CancelOrderWithCascade): the recovery takes its bins.
func (d *Dispatcher) cancelForRecovery(o *orders.Order, why string, cause CancelCause) (RedirectVerdict, string) {
	reason := "not redirected: " + why
	log.Printf("dispatch: order %d %s; cancelled, for the recovery to take its bins", o.ID, reason)
	if err := d.CancelOrderWithCascade(o, o.Requester(), reason, cause); err != nil {
		return RedirectRefused, reason
	}
	return RedirectCancelled, reason
}

// RedriveRedirects is PopRedirectHeld's re-driver, for one order (the staged
// hook) or for every order whose plan carries a redirect mark (0, the floor).
// It returns the orders whose row advanced.
//
// Statements: one order read (an order) or one population read (0); per order
// held at its wait, the claim's read, one fleet read when a send was tried,
// and the append path or one plan write when the rest is sent again.
func (d *Dispatcher) RedriveRedirects(orderID int64) []int64 {
	var advanced []int64
	for _, o := range d.heldCandidates(orderID, "redirect") {
		if d.redriveRedirectOrder(o) {
			advanced = append(advanced, o.ID)
		}
	}
	return advanced
}

// redriveRedirectOrder asks again for one redirect held at the order's wait,
// under the claim. Not yet written, it is redirectClaimed again. Written, the
// new rest is settled against the fleet (settleClaimed): held as sent, the row
// advances; held otherwise, or not held five minutes from the act, the order
// is cancelled for the recovery; no answer, the next ask; held none, sent
// again once the call that failed is settleResendAfter old. Its cancels are
// Core giving up (TermAbandoned). True when the row advanced.
// PIN: TestRedirectHome_TheHeldSendIsAskedAgainOrCancelled
func (d *Dispatcher) redriveRedirectOrder(peek *orders.Order) bool {
	if _, at := redirectAt(peek); at < 0 {
		return false
	}
	claim, err := d.claimWait(peek.ID, peek.WaitIndex)
	if err != nil {
		return false
	}
	defer claim.release()
	o := claim.order
	steps, at := redirectAt(o)
	if at < 0 {
		return false
	}
	mark, cause := *steps[at].Redirect, CancelCause{Code: protocol.TermAbandoned}
	if !mark.Written {
		v, _ := d.redirectClaimed(claim, steps, at, mark, cause)
		return v == RedirectSent
	}
	now := clock.Now().UTC()
	blocks, more := d.owedBlocks(o)
	landed, err := d.settleClaimed(claim, "redirect", true)
	var mismatch SegmentMismatchError
	switch {
	case landed:
		d.expectNextWait(o, blocks, more)
		d.evaluateLaneWaitAfterAppend(o)
		return true
	case errors.As(err, &mismatch):
		d.cancelForRecovery(o, "the robot system holds its route home other than as sent", cause)
		return false
	case now.Sub(mark.At) >= settleHandBackAfter:
		d.cancelForRecovery(o, "the robot system did not take its route home within five minutes", cause)
		return false
	case err != nil || now.Sub(mark.AskedAt) < settleResendAfter:
		return false
	}
	return d.sendRedirect(claim, steps, now)
}

// redirectAt is a live order's plan and the position of the wait it is at,
// when that wait carries the redirect mark; -1 otherwise.
func redirectAt(o *orders.Order) ([]resolvedStep, int) {
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok || protocol.IsTerminal(o.Status) {
		return nil, -1
	}
	if at := waitPosition(steps, o.WaitIndex); at >= 0 && steps[at].Redirect != nil {
		return steps, at
	}
	return nil, -1
}
