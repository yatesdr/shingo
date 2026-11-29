package engine

import (
	"strings"

	"shingo/protocol"
	"shingoedge/service"
	"shingoedge/store"
)

// SetCoreLoaders persists the Core-owned loader config to the durable Edge cache
// (full-state replace), refreshes the loader-store snapshot, warms the
// threshold-replay gate, and reconciles the second authority away. Called from
// the node-list-response handler alongside SetCoreNodes, so the cache — the
// loader resolvers' read source — rides every node-list sync.
//
// It returns the cache write's error, so the caller records the node list's
// digest only when the loaders actually landed; a later failure (the snapshot
// refresh, the claim reconcile) is logged and is not a failed apply, because
// the durable cache is already current and a resend would change nothing.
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
	// The positions of these loaders are the loader homes a save lets a source
	// name inside a group (domain.CoreNodeKinds.LegRefusal): held for the next
	// node list, and folded into the kinds held now, a set of their own.
	var homes []string
	for _, l := range loaders {
		for _, p := range l.Positions {
			homes = append(homes, p.CoreNodeName)
		}
	}
	e.coreNodesMu.Lock()
	e.coreLoaderHomes = homes
	e.coreNodeKinds = e.coreNodeKinds.WithLoaderHomes(homes)
	e.coreNodesMu.Unlock()
	// Swap the aggregate LoaderStore's immutable snapshot to the freshly-cached
	// config so resolution reads current loaders without re-querying the cache.
	if s, ok := e.loaderStore.(*aggregateLoaderStore); ok {
		if err := s.Refresh(); err != nil {
			e.logFn("core_loaders: loader-store snapshot refresh failed — keeping last-known-good: %v", err)
		}
	}
	// What the send makes this Edge take: windows on and off its loader
	// screens, a screen made where Core's pick became this Edge, and the v56
	// marks. Nothing when no loader's windows or pick moved (TakeLoaders).
	// With no held set to compare with, the send runs as a start does:
	// removals and marks, nothing added.
	arriving := service.FactsOfInfos(loaders, e.cfg.StationID())
	if known {
		e.takeLoaders("node-list sync", held, arriving, false)
	} else {
		e.takeLoaders("node-list sync", arriving, arriving, true)
	}
	// The board bin lists read the loaders; they rebuild on the next read.
	e.loaderGeneration.Add(1)
	// AFTER the cache and the snapshot, never before. A node whose stored claim
	// moves must be resolvable through the aggregate on the very next read, and
	// the aggregate is only current once Refresh has run.
	e.reconcileLoaderClaims(loaders)
	// A tile's loader block is read from this cache, and nothing else says it
	// moved. ApplyNodeList calls this only for a node list whose digest
	// differs from the one held.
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

// takeLoaders runs the take (StationService.TakeLoaders) and logs what it
// did; a failure is logged and is not the caller's: the cache is current, and
// the next send or start runs it again.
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
	if len(res.Kept) > 0 {
		e.logFn("core_loaders: %s: kept %s on screen for a running order; taken off once it ends", when, strings.Join(res.Kept, ", "))
	}
}

// reconcileLoaderClaims moves every stored manual_swap claim into the quarantine
// table, because Core owns loader configuration and a stored claim is a second
// authority for the same six facts SynthClaim serves. See
// store/claim_quarantine.go for the move, the predicate, and why the
// rows are archived rather than deleted.
//
// NEVER ON AN EMPTY LOADER SET. A short or empty loader list is a FAILED
// PROJECTION rather than a plant that retired its loaders: Core's
// BuildLoaderInfos fails the whole node list rather than ship one position short
// (store/loaders_sync.go), precisely so a read failure leaves the Edge on
// last-known-good. That guard should make an empty set unreachable here; this
// behaves as though it is not, because the cost of being wrong is a plant's
// operator-authored configuration and the cost of being careful is one sync.
//
// The refusal is logged only when it actually withheld something. A plant that
// simply has no loaders configured syncs an empty set on every heartbeat, and a
// line saying "declined to move the nothing that is there" on each one is noise
// that would bury the case this guard exists for.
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
	// Silent when nothing moved — the steady state once a non-empty sync has run,
	// because no door writes a manual_swap row after it: UpsertClaim refuses one,
	// and the style copy (cloneStyleTx) does not select one (notLoaderClaim in
	// store/processes/styles.go, pinned by
	// TestCloneStyle_LeavesWithheldConfigurationBehind). Before it the
	// population is NOT zero: rows survive from an upgrade from before the
	// quarantine, or a restored old database, until the first non-empty loader
	// set. This loop is what empties them. The loader cache is durable, so this
	// window opens once per database, not once per boot.
	for _, m := range moved {
		e.logFn("core_loaders: quarantined style_node_claims id=%d node=%s style=%d payload=%q — %s. "+
			"The row is in %s; restore it with INSERT ... SELECT if this was wrong.",
			m.ID, m.CoreNodeName, m.StyleID, m.PayloadCode,
			store.ClaimQuarantineReason, store.ClaimQuarantineTable)
	}
}
