package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/orders"
)

// operator_demand_unloader.go — the unloader's U1 full-in, asked of Core.
// Core sizes and places it (protocol.AskLoaderRetrieve, side-cycle origin;
// dispatch.ReplenishLoader) and the order reaches this Edge as a projection.
// The Edge decides when to ask: a release, CLEAR, PUSH EMPTY, the U2's
// pickup and landing, the startup sweep. The ask does not wait (AskLate): the
// trigger is an act of its own and returns. Until Core answers, the
// unloader's first window here carries the board's pending note
// (UnloaderAskNote); an ask that cannot be sent (the last ack does not name the
// kind) leaves the note up, and the next trigger asks again.

// unloaderAskKey is one pending U1 ask, by the window whose card says so and
// the parts it names, in order, joined.
type unloaderAskKey struct {
	window string
	parts  string
}

// MaybeCreateUnloaderFullIn asks Core for a U1, a full bin of payloadCode at
// the unloader that serves it, unless the order table already shows one
// coming (unloaderPullsCovered). Its one caller is the release commit's
// produce arm, when release.PlanLeg sets LegPlan.U1 (a produce, non-supply leg
// released capture_lineside): a changeover evac at count 0
// (evacDispositionForTask), the sim operator, or an API client. A station's
// produce RELEASE posts releaseBody (operator-release.js), which carries no
// disposition, so it does not reach here. The U2 empty-out goes from CLEAR
// (createUnloaderEmptyOut), not from this U1.
// PIN: TestPinFold_ProduceRelease
func (e *Engine) MaybeCreateUnloaderFullIn(payloadCode string) {
	loader, err := e.loaderStore.LoaderForPayload(domain.PayloadCode(payloadCode), domain.RoleConsume)
	if err != nil || loader == nil {
		return
	}
	if e.unloaderPullsCovered(loader, []domain.PayloadCode{domain.PayloadCode(payloadCode)}, "") {
		e.debugFn("side-cycle: unloader %s — a full-in of %s is already in flight; release offers nothing", loader.ID(), payloadCode)
		return
	}
	e.offerUnloaderFulls(loader, []domain.PayloadCode{domain.PayloadCode(payloadCode)})
}

// offerUnloaderFulls asks Core, in one ask, for a full of each payload offered
// that the unloader serves, in the order given, and returns without waiting.
// Callers: the auto_push gates (rePushOwnUnloader, rePushOwnUnloaderIfUncovered),
// the startup sweep (pushUnloaders) and MaybeCreateUnloaderFullIn. It costs one
// outbox row however many payloads, after one process-node read per window
// until this Edge's is found (ownWindow); nothing for an unloader with no
// inbound source or none of the payloads. Core answers the parts in one
// decision (TestSideCycleParts_TwentyPartsAtOneWindowIsOneAsk).
func (e *Engine) offerUnloaderFulls(loader *domain.Loader, payloads []domain.PayloadCode) {
	if loader == nil {
		return
	}
	if loader.InboundSource() == "" {
		// Fed by hand (forklift or press): no source to pull a full from, so
		// nothing is asked. The empty-out on CLEAR still goes.
		e.debugFn("side-cycle: unloader %s has no inbound_source — fed directly, no U1 asked", loader.ID())
		return
	}
	served := make([]string, 0, len(payloads))
	for _, p := range payloads {
		if p != "" && loader.ServesPayload(p) {
			served = append(served, string(p))
		}
	}
	if len(served) == 0 {
		return // nothing the unloader serves: no read, no ask
	}
	window, ok := e.ownWindow(loader)
	if !ok {
		return
	}
	e.askUnloaderFulls(loader, window, served)
}

// ownWindow is the first of the unloader's windows this Edge holds a process
// node for: where its board shows the pending note. ok is false for an
// unloader none of whose windows is this Edge's: Core sends every loader to
// every Edge, and an ask from here would order a bin to a window no operator
// here works. A read error reads as not ours, and is logged. One process-node
// read per window until one is found; no Core round trip.
// PIN: TestUnloaderSweep_ForeignWindowSkipsNotErrors, TestOfferUnloaderFulls_AProcessNodeReadErrorAsksNothing
func (e *Engine) ownWindow(loader *domain.Loader) (string, bool) {
	for _, w := range loader.DeliveryNodes() {
		node, err := e.db.GetProcessNodeByCoreNodeName(string(w))
		switch {
		case err == nil && node != nil:
			return string(w), true
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			e.logFn("side-cycle: unloader %s window %s: read its process node: %v — not asked from here", loader.ID(), w, err)
			return "", false
		}
	}
	e.debugFn("side-cycle: unloader %s has no window on this Edge — another Edge's to ask for", loader.ID())
	return "", false
}

// askUnloaderFulls sends one release's full-in ask for parts at the unloader,
// with the board's pending note on window until Core answers it.
func (e *Engine) askUnloaderFulls(loader *domain.Loader, window string, parts []string) {
	key := unloaderAskKey{window: window, parts: strings.Join(parts, ",")}
	// The note is up before the ask is out, so an answer cannot beat it.
	e.setUnloaderAsk(key, true)
	if !e.CoreAnswers(protocol.AskLoaderRetrieve) {
		e.logFn("side-cycle: unloader %s parts %v: %v — the board says it is not answered", loader.ID(), parts, doesNotAnswer(protocol.AskLoaderRetrieve))
		return
	}
	req := protocol.LoaderRetrieveRequest{
		LoaderKey: string(loader.ID()), Direction: protocol.LoaderRetrieveFull, Origin: protocol.LoaderAskSideCycle,
		Payloads: parts, Count: 1,
		// No demand: the U1 is event-driven (a full appeared, a window freed)
		// and has no process grain; no line's demand asked for this bin.
		OriginClass: orders.NoDemand().Class,
		// The operator processes the bin before the U2 fires: Core's sweep must
		// not confirm it on arrival.
		SkipAutoConfirm: true,
	}
	a, err := e.AskLate(protocol.AskLoaderRetrieve, req, 0, func(a *protocol.EdgeAnswer) {
		e.unloaderFullAnswered(loader, key, a)
	})
	switch {
	case err == nil:
		e.unloaderFullAnswered(loader, key, a)
	case errors.Is(err, ErrAskPending):
		// Out; the answer is taken when it comes (late above).
	default:
		e.logFn("side-cycle: unloader %s parts %v: ask not sent: %v", loader.ID(), parts, err)
	}
}

// unloaderFullAnswered is Core's answer to a release's full-in ask: the
// pending note goes, and what Core did with each part is logged. The orders
// themselves arrive as projections, ahead of the answer.
func (e *Engine) unloaderFullAnswered(loader *domain.Loader, key unloaderAskKey, a *protocol.EdgeAnswer) {
	e.setUnloaderAsk(key, false)
	res, err := askInto[protocol.LoaderRetrieveResponse](a)
	if err != nil {
		e.logFn("side-cycle: unloader %s parts %s: Core refused the U1: %v", loader.ID(), key.parts, err)
		return
	}
	if res.Skipped != "" {
		e.debugFn("side-cycle: unloader %s parts %s: no U1 — %s", loader.ID(), key.parts, res.Skipped)
	}
	for _, p := range res.Parts {
		if len(p.Created) > 0 {
			log.Printf("side-cycle: %d U1 order(s) by Core for unloader %s payload %s", len(p.Created), loader.ID(), p.PayloadCode)
			continue
		}
		e.debugFn("side-cycle: unloader %s payload %s: no U1 — %s", loader.ID(), p.PayloadCode,
			heldWhy(&protocol.LoaderRetrieveResponse{Skipped: p.Skipped, HeldBy: p.HeldBy}))
	}
}

// heldWhy is why Core made none: its Skipped, else each window held with its
// cause, in name order.
func heldWhy(res *protocol.LoaderRetrieveResponse) string {
	if res.Skipped != "" {
		return res.Skipped
	}
	held := make([]string, 0, len(res.HeldBy))
	for window, cause := range res.HeldBy {
		held = append(held, window+" "+cause)
	}
	slices.Sort(held)
	return "every window is spoken for (" + strings.Join(held, ", ") + ")"
}

// setUnloaderAsk puts up or takes down one pending U1 note, and nudges the
// boards when that changed what a board shows.
func (e *Engine) setUnloaderAsk(key unloaderAskKey, pending bool) {
	var changed bool
	if pending {
		_, had := e.unloaderAsks.LoadOrStore(key, struct{}{})
		changed = !had
	} else {
		_, changed = e.unloaderAsks.LoadAndDelete(key)
	}
	if changed {
		e.nudgeBoards()
	}
}

// UnloaderAskNote is the board's sentence for a window whose unloader has a
// U1 asked of Core and not answered (the station view's ask_pending), blank
// when none is out.
func (e *Engine) UnloaderAskNote(coreNodeName string) string {
	seen := map[string]bool{}
	var parts []string
	e.unloaderAsks.Range(func(k, _ any) bool {
		if key := k.(unloaderAskKey); key.window == coreNodeName {
			for _, p := range strings.Split(key.parts, ",") {
				if !seen[p] {
					seen[p] = true
					parts = append(parts, p)
				}
			}
		}
		return true
	})
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("A full of %s is asked of Core; no answer yet", parts[0])
	}
	return fmt.Sprintf("Fulls of %d parts are asked of Core; no answer yet", len(parts))
}

// pushUnloaders is the unloaders' startup sweep: it asks Core, once per consume
// loader, for a full of each payload it serves. Core's count makes it safe to
// repeat: an already-covered window gets nothing. A consume loader drains (a
// full whenever a window frees); its stored replenishment is not
// read, as Core refuses threshold on one (service.ErrConsumeThreshold) and
// does not gate a release's full by it
// (TestPortedBudget_SideCycleIsNotGatedByReplenishment).
func (e *Engine) pushUnloaders() {
	loaders, err := e.loaderStore.Loaders(domain.RoleConsume)
	if err != nil {
		e.logFn("side-cycle: push-unloaders list: %v", err)
		return
	}
	for _, l := range loaders {
		e.offerUnloaderFulls(l, l.PayloadSet())
	}
}

// SweepPushUnloaders runs pushUnloaders on each registration ack, for windows
// that freed while the Edge was offline. A sweep already running makes it
// return, so a re-register storm does not stack sweeps.
func (e *Engine) SweepPushUnloaders() {
	if !e.sweepingUnloaders.CompareAndSwap(false, true) {
		return // a sweep is already running — a re-register storm must not stack them
	}
	defer e.sweepingUnloaders.Store(false)
	e.pushUnloaders()
}
