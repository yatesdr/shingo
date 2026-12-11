package dispatch

import (
	"database/sql"
	"errors"
	"fmt"

	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// An unloader's drain moves the part-less carts its boxes name
// (loaders.DrainStates) out of its inbound source into its free windows,
// where the crew strips and re-sorts them; the card walks such a cart as an
// empty (engine/unloader_lines.go). An unloader pulls only fulls of its parts
// (ReplenishLoader) and partials with Accept partials, so without a drain a
// press whose outbound is a plain group strands SEND BACK's leftover-tote cart
// there. Each move names its bin, so it goes straight to dispatch, never
// reaches an empty finder, and lifts off no line position.

// DrainLoader moves carts of the states an unloader ticked from its inbound
// source into its free windows, one move per free window, and returns how many
// it made. The windows are loaders.DeliveryTargets for a part-less carrier,
// judged by freeWindows and taking only a cart windowAdmits; the carts are
// bins.ListDrainableInGroup's, best first; a level declared on the source since
// the save stops the pull (store.DeclaresLevel). The decision and the acquire
// run under the loader's lock (loaderLock), the one ReplenishLoader decides
// under, so a drain and a full ask at one unloader are decided one at a time,
// first come first served, with no preference between them.
// PIN: TestDrain_AndAFullAskNeverShareAWindow
func (d *Dispatcher) DrainLoader(loaderID int64) (int, error) {
	l, err := d.db.GetLoader(loaderID)
	if err != nil {
		return 0, fmt.Errorf("drain loader %d: %w", loaderID, err)
	}
	if !drainsAt(l) {
		return 0, nil
	}
	mu := d.loaderLock(loaderID)
	mu.Lock()
	defer mu.Unlock()
	return d.drainLocked(l)
}

// drainsAt reports whether a loader's own row lets it drain, reading nothing:
// a live unloader with a box ticked, an inbound source and shared windows, and
// not stage 1 of a pair. The save refuses a box everywhere else
// (LoaderService.checkDrains) and the page draws boxes where the save keeps
// them (LoaderService.DrainAllowed); this keeps a row the save never wrote
// from pulling. Stage 2 of a pair is known only by a read and a pair is born
// with its boxes off, so that is the save's alone. A save that leaves a box on
// drains at once (engine SaveLoader); a create drains nothing until its homes
// are added, since a new loader has no windows.
func drainsAt(l *loaders.Loader) bool {
	return l != nil && l.ArchivedAt == nil && len(l.Drains) > 0 &&
		l.Role == loaders.RoleConsume && l.InboundSource != "" &&
		l.SecondStageLoaderID == nil && l.Layout == loaders.LayoutSharedWindow
}

// drainLocked is DrainLoader's decision and moves, with the loader's lock held.
func (d *Dispatcher) drainLocked(l *loaders.Loader) (int, error) {
	source, err := d.db.GetNodeByDotName(l.InboundSource)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && source == nil:
		// The save resolve-checks the source; a node deleted since leaves
		// nothing to drain.
		d.dbg("drain loader=%d: inbound source %q names no node", l.ID, l.InboundSource)
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("%s drains from %q: %w", l.Name, l.InboundSource, err)
	}
	isKanban, err := d.db.DeclaresLevel(source.ID)
	if err != nil {
		return 0, err
	}
	if isKanban {
		d.dbg("drain loader=%d: %s declares a level now; an unloader never drains a kanban", l.ID, source.Name)
		return 0, nil
	}
	windows, err := d.drainWindows(l)
	if err != nil {
		return 0, err
	}
	free, err := d.freeWindows(windows)
	if err != nil || len(free) == 0 {
		return 0, err
	}
	carts, err := d.db.ListDrainableCarts(source.ID, l.Drains.Ticked())
	if err != nil || len(carts) == 0 {
		return 0, err
	}
	return d.pullInto(free, carts, DrainEdgeUUIDPrefix, "drain for "+l.Name)
}

// drainWindows is the loader's delivery targets for a part-less carrier, as
// nodes, in target order: two reads, and one per target.
func (d *Dispatcher) drainWindows(l *loaders.Loader) ([]*nodes.Node, error) {
	homes, err := d.db.ListLoaderHomes(l.ID)
	if err != nil {
		return nil, err
	}
	names, err := d.db.LoaderMemberNodeNames(l.ID)
	if err != nil {
		return nil, err
	}
	targets, _ := loaders.DeliveryTargets(loaders.DeliveryTargetsInput{
		Layout: l.Layout, FunnelWindows: l.FunnelWindows, Homes: homes, NodeNames: names,
	})
	ids := make(map[string]int64, len(names))
	for id, name := range names {
		ids[name] = id
	}
	windows := make([]*nodes.Node, 0, len(targets))
	for _, t := range targets {
		w, err := d.db.GetNode(ids[t.NodeName])
		if err != nil {
			return nil, err
		}
		windows = append(windows, w)
	}
	return windows, nil
}
