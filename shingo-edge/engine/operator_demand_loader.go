package engine

import (
	"log"

	"shingoedge/domain"
	"shingoedge/orders"
)

// operator_demand_loader.go — a produce loader's window-free push
// (rePushOwnLoader, SweepPushLoaders). Its automatic replenishment is Core's.
// The push, like the operator's REQUEST EMPTY (RequestEmptyBin), asks Core
// (askLoaderEmpties), which counts what is in flight and orders the rest;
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

// stageOperatorEmpty asks Core for loader empties when a window frees up on an
// operator-driven loader: the push is driven by what the operator physically
// did, which Core does not observe, so the Edge asks; Core counts what is in
// flight, which windows are spoken for and what stands on them, and orders the
// rest (askLoaderEmpties). Returns how many Core made.
//
// count is the desired total in flight for the payload, as Core reads it: the
// asking episode's own outstanding orders are subtracted there. origin
// attributes what Core makes and comes from the CALLER; the opportunistic push
// serves no demand episode and passes orders.NoDemand().
func (e *Engine) stageOperatorEmpty(loader *domain.Loader, payload domain.PayloadCode, count int, member domain.NodeID, origin orders.Origin) (int, error) {
	if loader == nil || count <= 0 {
		return 0, nil
	}
	coreNode := string(loader.ID())
	if loader.InboundSource() == "" {
		// No inbound source to pull empties from — a forklift/press-fed loader is
		// supplied directly (operator stages empties at the window). Nothing to
		// ask for. Symmetric to the unloader's no-inbound gate in offerUnloaderFulls.
		e.debugFn("loader_push: loader=%s payload=%s skipped — no inbound source (fed directly)",
			coreNode, payload)
		return 0, nil
	}
	res, err := e.askLoaderEmpties(loader, payload, count, member, origin)
	if err != nil {
		e.logFn("loader_push: loader=%s payload=%s ask: %v", coreNode, payload, err)
		return 0, err
	}
	e.logFn("loader_push: loader=%s payload=%q want=%d created=%d held=%v skipped=%q",
		coreNode, payload, res.Want, len(res.Created), res.HeldBy, res.Skipped)
	return len(res.Created), nil
}

// maybeStageLoaderEmpty asks Core for one empty at an operator-driven loader;
// Core makes none when one is already coming or a window holds it. The empty
// names no payload: no part's demand is behind an opportunistic stage, and
// the operator picks the payload at LoadBin. A blank ask takes any empty
// Core's window derivation admits (Finder.wantedEmpty).
func (e *Engine) maybeStageLoaderEmpty(loader *domain.Loader) {
	if loader == nil {
		return
	}
	// A loader with no payloads and no positions is set up to load nothing.
	if len(loader.PayloadSet()) == 0 && len(loader.Positions()) == 0 {
		return // misconfigured loader — nothing to stage against
	}
	// No in-flight pre-check here: Core counts what is coming and what stands
	// on the windows (HeldBy names the window).
	if _, err := e.stageOperatorEmpty(loader, "", 1, "", orders.NoDemand()); err != nil { // opportunistic push: payload-agnostic, no member
		e.logFn("loader-push: stage empty at loader=%s failed: %v", loader.ID(), err)
	}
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
