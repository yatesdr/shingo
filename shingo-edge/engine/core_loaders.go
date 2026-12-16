package engine

import (
	"strings"

	"shingo/protocol"
	"shingoedge/service"
	"shingoedge/store"
)

// SetCoreLoaders persists Core's loader config to the Edge's cache (a whole
// replace), refreshes the loader-store snapshot, takes what the send moved on
// and off this Edge's loader screens (takeLoaders), and quarantines the stored
// manual_swap claims (reconcileLoaderClaims). ApplyNodeList calls it beside
// SetCoreNodes, so the cache, the loader resolvers' source, rides every
// node-list sync. It returns the cache write's error, so the caller holds the
// list's digest only when the loaders landed; a later failure is logged and is
// not a failed apply: the cache is current, and a resend would change nothing.
func (e *Engine) SetCoreLoaders(loaders []protocol.LoaderInfo) error {
	// The set held before this send, which the take compares it with: in
	// memory from the last send or the engine's start, else the cache, read
	// once before it is replaced.
	held, known := e.stationService.LoaderFactsHeld()
	if !known {
		held, known = e.cachedLoaderFacts()
	}
	if err := e.db.ReplaceCoreLoaders(loaders); err != nil {
		e.logFn("core_loaders: cache replace failed (%d loaders) — keeping last-known-good: %v", len(loaders), err)
		return err
	}
	if len(loaders) > 0 {
		e.debugFn("core_loaders: cached %d loader(s) from node-list sync", len(loaders))
	}
	// Swap the aggregate LoaderStore's immutable snapshot to the freshly-cached
	// config so resolution reads current loaders without re-querying the cache.
	if s, ok := e.loaderStore.(*aggregateLoaderStore); ok {
		if err := s.Refresh(); err != nil {
			e.logFn("core_loaders: loader-store snapshot refresh failed — keeping last-known-good: %v", err)
		}
	}
	// What the send makes this Edge take: windows on and off its loader
	// screens, a screen made where Core's pick became this Edge, and the marks
	// on positions a Core loader holds. Nothing when no loader's windows or pick
	// moved (TakeLoaders). With no held set to compare with, the send runs as a
	// start does: removals and marks, nothing added.
	arriving := service.FactsOfInfos(loaders, e.cfg.StationID())
	if known {
		e.takeLoaders("node-list sync", held, arriving, false)
	} else {
		e.takeLoaders("node-list sync", arriving, arriving, true)
	}
	// The board bin lists read the loaders; they rebuild on the next read.
	e.loaderGeneration.Add(1)
	// After the cache and the snapshot: a node whose stored claim moves
	// resolves through the aggregate on the next read, current once Refresh
	// has run.
	e.reconcileLoaderClaims(loaders)
	// A tile's loader block is read from this cache, and nothing else says it
	// moved. ApplyNodeList skips a list whose digest it already holds.
	e.nudgeBoards()
	return nil
}

// cachedLoaderFacts reads Core's loader set from the cache, as this Edge held
// it before a send or at its start; ok is false when the read failed.
func (e *Engine) cachedLoaderFacts() ([]service.LoaderFacts, bool) {
	cls, err := e.db.ListCoreLoaders()
	if err != nil {
		e.logFn("core_loaders: read the loader cache for the take: %v", err)
		return nil, false
	}
	return service.FactsOfCoreLoaders(cls, e.cfg.StationID()), true
}

// takeLoaders runs the take (StationService.TakeLoaders), logs what it did,
// and publishes the claims report the seats of the windows it put on a screen
// wait for (publishAwaited); a failure is logged and is not the caller's: the
// cache is current, and the next send or start runs it again.
func (e *Engine) takeLoaders(when string, held, arriving []service.LoaderFacts, start bool) {
	if e.stationService == nil {
		return
	}
	res, err := e.stationService.TakeLoaders(held, arriving, start)
	if err != nil {
		e.logFn("core_loaders: %s: the loader take stopped: %v", when, err)
	}
	if res.Marked > 0 {
		e.logFn("core_loaders: %s: marked %d position(s) a Core loader holds as loader windows", when, res.Marked)
	}
	for _, c := range res.Changes {
		e.logFn("core_loaders: %s: %s", when, c)
	}
	// The windows it put on a screen are claims at Core, and their seats wait
	// for the claims report, which no spec-change doorbell rings for the take.
	e.publishAwaited()
	if len(res.Kept) > 0 {
		e.logFn("core_loaders: %s: kept %s on screen for a running order; taken off once it ends", when, strings.Join(res.Kept, ", "))
	}
}

// reconcileLoaderClaims moves every stored manual_swap claim into the
// quarantine table: Core owns loader configuration, and a stored claim is a
// second authority for the six facts SynthClaim serves (store/claim_quarantine.go
// says why the rows are archived, not deleted). An empty loader set moves
// nothing: it reads as a failed projection, not a plant that retired its
// loaders. Core's BuildLoaderInfos fails the whole node list rather than ship
// it short (shingo-core/store/loaders_sync.go), but a wrong guess here costs a
// plant's operator-authored configuration. The refusal is logged when it
// withholds a stored claim and is silent otherwise, as on a plant with none.
// PIN: TestFeedsPin_EmptyLoaderSet
func (e *Engine) reconcileLoaderClaims(loaders []protocol.LoaderInfo) {
	if len(loaders) == 0 {
		stored, err := e.db.CountLoaderClaims()
		if err != nil {
			e.logFn("core_loaders: empty loader set — claim reconcile skipped, and the stored-claim count could not be read: %v", err)
			return
		}
		if stored > 0 {
			e.logFn("core_loaders: empty loader set — %d stored manual_swap claim(s) LEFT IN PLACE. "+
				"An empty set is a failed loader projection, not a retired plant; nothing is quarantined until Core sends a real one.", stored)
		}
		return
	}

	keys := make([]string, 0, len(loaders))
	for _, l := range loaders {
		keys = append(keys, l.LoaderKey)
	}
	moved, err := e.db.QuarantineLoaderClaims(keys)
	if err != nil {
		e.logFn("core_loaders: claim reconcile failed — nothing moved: %v", err)
		return
	}
	// Silent when nothing moved, the steady state after a non-empty sync: no
	// door writes a manual_swap row (UpsertClaim refuses one, cloneStyleTx
	// selects none by notLoaderClaim). Rows from before the quarantine, or a
	// restored old database, move on the first non-empty set.
	// PIN: TestCloneStyle_LeavesWithheldConfigurationBehind, TestFirstLoaderSync_MovesTheStoredClaim
	for _, m := range moved {
		e.logFn("core_loaders: quarantined style_node_claims id=%d node=%s style=%d payload=%q — %s. "+
			"The row is in %s; restore it with INSERT ... SELECT if this was wrong.",
			m.ID, m.CoreNodeName, m.StyleID, m.PayloadCode,
			store.ClaimQuarantineReason, store.ClaimQuarantineTable)
	}
}
