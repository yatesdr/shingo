package engine

import (
	"errors"
	"log"

	"shingo/protocol"

	"shingoedge/domain"
	"shingoedge/orders"
)

// operator_demand_loader.go — a produce loader's window-free push
// (rePushOwnLoader, SweepPushLoaders). Its automatic replenishment is Core's.
// The push, like the operator's REQUEST EMPTY (RequestEmptyBin), asks Core
// (loaderEmptiesAsk), which counts what is in flight and orders the rest;
// every carrier a loader or unloader asks for is Core's to count
// (loader_retrieve_ask.go). An order a claim sends straight to a window (a
// changeover's retrieve, a cell's move) is the Edge's, and Core holds the
// window against the asks once it is there
// (TestLoaderWindows_AClaimDrivenDeliveryIsSeenByItsArm).
// Removed: the DemandSignal trigger, the threshold receiver and L1Source.

// nodeIDStrings projects typed NodeIDs to the plain strings the order-query layer
// keys on (the boundary where typed IDs meet the legacy string columns).
func nodeIDStrings(ns []domain.NodeID) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = string(n)
	}
	return out
}

// maybeStageLoaderEmpty asks Core for one empty at an operator-driven loader
// whose window freed up: the operator's own act, which Core does not observe.
// Core counts what is coming and what stands on the windows, and makes none
// when one is there already. It does not wait for the answer: a full's landing
// calls it from the handler of Core's message, and the answer comes on the
// same reader, so a wait there only holds up every other message.
// The empty names no payload: no part's demand is behind it, and the operator
// picks the part at LoadBin.
// PIN: TestLoaderPush_DoesNotWaitForItsAnswer
func (e *Engine) maybeStageLoaderEmpty(loader *domain.Loader) {
	// A loader with no payloads and no positions is set up to load nothing.
	if len(loader.PayloadSet()) == 0 && len(loader.Positions()) == 0 {
		return // misconfigured loader — nothing to stage against
	}
	if loader.InboundSource() == "" {
		// Fed directly: the operator or a forklift brings its empties, and there
		// is no source to ask from. As the unloader's (offerUnloaderFulls).
		e.debugFn("loader_push: loader=%s skipped — no inbound source (fed directly)", loader.ID())
		return
	}
	if why := e.link.Takes(protocol.AskLoaderRetrieve); why != nil {
		e.logFn("loader_push: loader=%s: no %s asked: %v", loader.ID(), protocol.AskLoaderRetrieve, why)
		return
	}
	req := loaderEmptiesAsk(loader, "", "", orders.NoDemand())
	a, err := e.AskLate(protocol.AskLoaderRetrieve, req, 0, func(a *protocol.EdgeAnswer) { e.loaderEmptyAnswered(loader, a) })
	switch {
	case err == nil:
		e.loaderEmptyAnswered(loader, a)
	case !errors.Is(err, ErrAskPending):
		e.logFn("loader_push: loader=%s ask not sent: %v", loader.ID(), err)
	}
}

// loaderEmptyAnswered logs what Core did with a push's ask. The order itself
// arrives as a projection.
func (e *Engine) loaderEmptyAnswered(loader *domain.Loader, a *protocol.EdgeAnswer) {
	res, err := askInto[protocol.LoaderRetrieveResponse](a)
	if err != nil {
		e.logFn("loader_push: loader=%s: Core refused the empty: %v", loader.ID(), err)
		return
	}
	e.logFn("loader_push: loader=%s want=%d created=%d held=%v skipped=%q",
		loader.ID(), res.Want, len(res.Created), res.HeldBy, res.Skipped)
}

// SweepPushLoaders asks for an empty at every operator-staged produce loader, a
// stage 2 excepted (TakesBare: stage 1 brings its carts), on each registration
// ack, so a loader left empty while the Edge was down gets one. A sweep
// already running makes it return.
func (e *Engine) SweepPushLoaders() {
	if !e.sweepingLoaders.CompareAndSwap(false, true) {
		return // a sweep is already running — a re-register storm must not stack them
	}
	defer e.sweepingLoaders.Store(false)
	loaders, err := e.loaders().Loaders(domain.RoleProduce)
	if err != nil {
		e.logFn("loader-push: startup sweep list produce loaders: %v", err)
		return
	}
	swept := 0
	for _, l := range loaders {
		// A threshold loader is Core's to feed, and Core's pages say when its
		// thresholds are unset; the Edge holds no copy.
		if !l.UsesOperatorStaging() || l.TakesBare() {
			continue
		}
		e.maybeStageLoaderEmpty(l)
		swept++
	}
	if swept > 0 {
		log.Printf("loader-push: startup sweep covered %d operator-staged loader(s)", swept)
	}
}
