// window_pulls.go: the triggers of Core's two window pulls, the goroutines they
// run on, and the confirm of a landed pull's move. The pulls decide in
// dispatch (dispatch/loader_window.go): stage 2's (PullStage2, a bare cart from
// a two-stage unloader's wait group into a free stage-2 window) and the drain
// (DrainLoader, a part-less cart from an unloader's inbound source into a free
// window). Each move names its bin, so it never reaches an empty finder. The
// triggers are events (a bin leaving a window, an order completing into a wait
// group or an inbound source), a startup sweep and a loader save that leaves a
// box on (SaveLoader); each reads the loaders once (readWindowPulls) and runs
// both pulls on a goroutine, the loader lock making one move per free window.

package engine

import (
	"strings"

	"shingo/protocol/gogroup"
	"shingo/protocol/lockcheck"
	"shingocore/dispatch"
	"shingocore/internal/lockorder"
	"shingocore/service"
	"shingocore/store/loaders"
	"shingocore/store/orders"
)

// stage2Receipt and drainReceipt are the receipt types Core files when it
// confirms its own landed pull: stage 2's, and the drain's
// (dispatch.DrainEdgeUUIDPrefix).
const (
	stage2Receipt = "core_s2_landed"
	drainReceipt  = "core_drain_landed"
	// surplusReceipt is the surplus arm's (engine/kanban_surplus.go), a window or a
	// source's slot alike.
	surplusReceipt = "core_surplus_landed"
	// spareReceipt is a kept spot's, its refill and its take-home alike
	// (dispatch.KeepSpare).
	spareReceipt = "core_spare_landed"
	// sendOutReceipt is that of the move a LOAD or a CLEAR owes its bin
	// (dispatch.SendOutWith).
	sendOutReceipt = "core_out_landed"
)

// stage2Puller tracks the trigger goroutines of both window pulls (stage 2's
// and the drain's, each decided under its loader's own lock in dispatch) so
// Stop can wait for them. The zero value is ready.
type stage2Puller = goGroup[lockorder.Stage2Pulls]

// goGroup tracks goroutines so a stop can wait for them: the window pulls'
// (stage2Puller) and every loop and hand-off the engine starts (Engine.loops).
// It is protocol/gogroup's Group under the names this package and the docs
// generator read (shared/scripts/docgen loops.go takes a spawn on a goGroup
// for a go statement). The zero value is ready; R ranks its lock
// (internal/lockorder), a leaf.
type goGroup[R lockcheck.Ranked] struct{ g gogroup.Group[R] }

// spawn runs fn on a tracked goroutine, or not at all once stopped.
func (p *goGroup[R]) spawn(fn func()) { p.g.Spawn(fn) }

// stop refuses new goroutines and waits for the running ones.
func (p *goGroup[R]) stop() { p.g.Stop() }

// SaveLoader saves a loader's settings (service.LoaderService.Update) and, when
// the save leaves a drain box on, drains at once: ticking a box is the crew
// asking for exactly that, so it does not wait for a window to free, a cart to
// arrive or a restart. The drain takes the loader's own lock
// (dispatch.DrainLoader). A save with every box off drains nothing, and the
// save is stored whatever the drain answers, so its error is logged.
//
// THE UPDATE DOOR ONLY. A new loader has no windows until its homes are
// added, so the create door drains nothing at the save and saves through the
// service; the drain then runs at the events above.
func (e *Engine) SaveLoader(u service.LoaderUpdate) error {
	if err := e.loaderService.Update(u); err != nil {
		return err
	}
	if len(u.Drains) > 0 {
		if _, err := e.dispatcher.DrainLoader(u.ID); err != nil {
			e.logFn("engine: save loader %d: drain at the save: %v", u.ID, err)
		}
	}
	return nil
}

// pullPairsAsync runs a pull for each stage-1 id on the tracked goroutine.
func (e *Engine) pullPairsAsync(stage1IDs ...int64) {
	for _, id := range stage1IDs {
		id := id
		e.stage2.spawn(func() {
			if _, err := e.dispatcher.PullStage2(id); err != nil {
				e.logFn("engine: stage-2 pull for loader %d: %v", id, err)
			}
		})
	}
}

// drainAsync runs an unloader's drain (dispatch.DrainLoader) for each loader id
// on the same tracked goroutines: the loader's own lock serializes them, so a
// burst of triggers makes one move per free window.
func (e *Engine) drainAsync(loaderIDs ...int64) {
	for _, id := range loaderIDs {
		id := id
		e.stage2.spawn(func() {
			if _, err := e.dispatcher.DrainLoader(id); err != nil {
				e.logFn("engine: drain for loader %d: %v", id, err)
			}
		})
	}
}

// windowPulls is the loader set as Core's two window pulls read it, from ONE
// read of the loaders, so an event that may concern either reads them once and
// runs both.
type windowPulls struct {
	// pairs is the live pairs whose stage 2 pulls from a wait group: stage-1
	// id → the group's node id. stage2 maps the stage-2 id back to stage 1's.
	pairs  map[int64]int64
	stage2 map[int64]int64
	// drains is the unloaders with a drain box ticked and an inbound source:
	// loader id → the source's node id. DrainLoader re-checks the row.
	drains map[int64]int64
}

func (p windowPulls) none() bool { return len(p.pairs) == 0 && len(p.drains) == 0 }

// readWindowPulls reads the loaders once and resolves each pull's group: one
// statement, and one per pull-mode pair and per draining unloader.
func (e *Engine) readWindowPulls() (windowPulls, error) {
	all, err := e.db.ListLoaders()
	if err != nil {
		return windowPulls{}, err
	}
	byID := make(map[int64]*loaders.Loader, len(all))
	for i := range all {
		byID[all[i].ID] = &all[i]
	}
	p := windowPulls{pairs: map[int64]int64{}, stage2: map[int64]int64{}, drains: map[int64]int64{}}
	groupOf := func(name string) (int64, bool) {
		g, err := e.db.GetNodeByDotName(name)
		if err != nil || g == nil {
			return 0, false
		}
		return g.ID, true
	}
	for _, l := range all {
		if len(l.Drains) > 0 && l.InboundSource != "" {
			if id, ok := groupOf(l.InboundSource); ok {
				p.drains[l.ID] = id
			}
		}
		if l.SecondStageLoaderID == nil {
			continue
		}
		two, ok := byID[*l.SecondStageLoaderID]
		if !ok || two.InboundSource == "" {
			continue
		}
		if id, ok := groupOf(two.InboundSource); ok {
			p.pairs[l.ID] = id
			p.stage2[two.ID] = l.ID
		}
	}
	return p, nil
}

// startTwoStage is the two-stage unloaders' startup. Every pair is re-derived
// first (LoaderService.SyncPairs): each stage's group kept in step with its
// windows and stage 1's destination derived; no group is made at the start,
// only at the plant's save (loader_group.go). Then a cart that
// reached a wait group or a drained unloader's inbound source while Core was
// down, or a window freed then, is pulled now rather than on the next event.
func (e *Engine) startTwoStage() {
	e.loaderService.SyncPairs()
	e.sweepWindowPulls()
}

// sweepWindowPulls is the startup trigger: every pull-mode pair and every
// draining unloader, once.
func (e *Engine) sweepWindowPulls() {
	p, err := e.readWindowPulls()
	if err != nil {
		e.logFn("engine: window pulls' startup sweep: %v", err)
		return
	}
	for id := range p.pairs {
		e.pullPairsAsync(id)
	}
	for id := range p.drains {
		e.drainAsync(id)
	}
}

// onWindowLeft is the pickup trigger: a bin left a node, and if that node is a
// window of a pull-mode pair's stage 2 or of a draining unloader the window may
// now be free.
func (e *Engine) onWindowLeft(fromNodeID int64) {
	if fromNodeID == 0 {
		return
	}
	h, err := e.db.GetLoaderHomeByPositionNode(fromNodeID)
	if err != nil || h == nil {
		return
	}
	p, err := e.readWindowPulls()
	if err != nil {
		e.logFn("engine: window pull trigger: %v", err)
		return
	}
	if stage1ID, ok := p.stage2[h.LoaderID]; ok {
		e.pullPairsAsync(stage1ID)
	}
	if _, ok := p.drains[h.LoaderID]; ok {
		e.drainAsync(h.LoaderID)
	}
}

// landedReceipt is the receipt type Core files when it confirms a landed order
// of one of its own window pulls, of the surplus arm, of a kept spot or of a tap
// at a window, by the order's prefix, or "" for any other order.
func landedReceipt(edgeUUID string) string {
	switch {
	case strings.HasPrefix(edgeUUID, dispatch.Stage2EdgeUUIDPrefix):
		return stage2Receipt
	case strings.HasPrefix(edgeUUID, dispatch.DrainEdgeUUIDPrefix):
		return drainReceipt
	case strings.HasPrefix(edgeUUID, dispatch.SurplusEdgeUUIDPrefix):
		return surplusReceipt
	case strings.HasPrefix(edgeUUID, dispatch.SpareEdgeUUIDPrefix):
		return spareReceipt
	case strings.HasPrefix(edgeUUID, dispatch.SendOutEdgeUUIDPrefix):
		return sendOutReceipt
	}
	return ""
}

// onWindowPullOrderCompleted handles both halves of the completion event for
// the window pulls. An order landedReceipt names that is DELIVERED is confirmed
// here: nobody stands at a window, a kept spot, a bin's home or a market to
// receive it, and until the auto-confirm sweep a delivered order would stay
// live, so its place would read as awaiting a bin (its bin is free from the
// landing). And an order delivering into a wait group, or into a draining
// unloader's inbound source, is a cart arriving there, which may be pulled: a
// kept spot's take-home and a stage 1's cleared cart among them, once confirmed.
// PIN: TestScenario_LoaderWindow_ATwoStageUnloader (integration/scenarios)
// PIN: TestSpareKeep_FromAWrongBinToTheSpare
// PIN: TestDrain_FiresOnPickupOnArrivalAndAtStartup
func (e *Engine) onWindowPullOrderCompleted(ev OrderCompletedEvent) {
	if receipt := landedReceipt(ev.EdgeUUID); receipt != "" {
		order, err := e.db.GetOrder(ev.OrderID)
		if err != nil || order == nil || e.dispatcher == nil {
			return
		}
		if order.Status == dispatch.StatusDelivered {
			// On the tracked goroutine, so the confirm lands after this event's
			// subscriber chain has finished — the same order the compound-child
			// auto-confirm gets by running after MarkDelivered returns
			// (wiring_vendor_status.go).
			e.stage2.spawn(func() {
				if _, err := e.dispatcher.Lifecycle().ConfirmReceipt(order, order.Requester(), receipt, 0); err != nil {
					e.logFn("engine: confirm landed order %d (%s): %v", order.ID, receipt, err)
				}
			})
			return
		}
		if receipt != spareReceipt && receipt != sendOutReceipt {
			return
		}
	}
	p, err := e.readWindowPulls()
	if err != nil || p.none() {
		return
	}
	order, err := e.db.GetOrder(ev.OrderID)
	if err != nil || order == nil {
		return
	}
	e.pullOnArrival(order, p)
}

// pullOnArrival pulls for every pair whose wait group holds the order's
// delivery node, and drains every unloader whose inbound source is that node
// or holds it.
func (e *Engine) pullOnArrival(order *orders.Order, p windowPulls) {
	if order.DeliveryNode == "" {
		return
	}
	node, err := e.db.GetNodeByDotName(order.DeliveryNode)
	if err != nil || node == nil {
		return
	}
	ancestors := map[int64]bool{}
	for n, depth := node, 0; n != nil && n.ParentID != nil && depth < 32; depth++ {
		ancestors[*n.ParentID] = true
		if n, err = e.db.GetNode(*n.ParentID); err != nil {
			break
		}
	}
	for stage1ID, groupID := range p.pairs {
		if ancestors[groupID] {
			e.pullPairsAsync(stage1ID)
		}
	}
	for loaderID, sourceID := range p.drains {
		if sourceID == node.ID || ancestors[sourceID] {
			e.drainAsync(loaderID)
		}
	}
}
