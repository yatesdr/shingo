package dispatch

import (
	"errors"
	"log"

	"shingocore/dispatch/binresolver"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// kanban_surplus.go — dispatch's half of the surplus arm: the moves, under the locks a
// window pull's are. The engine's keeper decides what is above its want and where it
// may go (engine/kanban_surplus.go).

// SurplusEdgeUUIDPrefix marks the arm's moves (store.SurplusEdgeUUIDPrefix, beside the
// read that finds them). The engine confirms a landed one, as it does a window pull's.
const SurplusEdgeUUIDPrefix = store.SurplusEdgeUUIDPrefix

// SurplusToWindows moves carts, in the order given, into the free windows of a
// live unloader, and returns the ids it moved and how many windows it found
// free. At most (free - 1 - reserve) moves, reserve being what the keeper knows
// is coming off the line, so the next full has somewhere to land; a window lost
// since it was read takes one more off. It decides under the loader's own lock
// (loaderLock); KanbanKeeper.mu is inner by rank, so taking this under it fails
// a lockcheck build. A cart another mover reserved since it was read refuses
// the issue, and the next cart is asked.
// PIN: TestKanbanSurplus_TheLoaderLockOutranksTheKeepersOwn
func (d *Dispatcher) SurplusToWindows(loaderID int64, windows []*nodes.Node, carts []*bins.Bin, desc string, reserve int) ([]int64, int, error) {
	mu := d.loaderLock(loaderID)
	mu.Lock()
	defer mu.Unlock()
	free, err := d.freeWindows(windows)
	if err != nil || len(free) < 2 {
		return nil, len(free), err
	}
	budget := len(free) - 1 - reserve
	reads := &binresolver.FenceReads{DB: d.db}
	taken := map[int64]bool{}
	var moved []int64
	for _, w := range free {
		if len(moved) >= budget {
			break
		}
		for _, c := range carts {
			if taken[c.ID] {
				continue
			}
			ok, err := windowAdmits(w, c, reads)
			if err != nil {
				return moved, len(free), err
			}
			if !ok {
				continue
			}
			station := d.windowStation(w)
			err = d.windowMove(SurplusEdgeUUIDPrefix, desc, c, w, station, station)
			if errors.Is(err, ErrWindowTaken) {
				budget--
				d.dbg("%s: %s was taken since it was read free", desc, w.Name)
				break
			}
			taken[c.ID] = true
			if err != nil {
				log.Printf("dispatch: %s: cart %s to %s: %v", desc, c.Label, w.Name, err)
				continue
			}
			moved = append(moved, c.ID)
			break
		}
	}
	return moved, len(free), nil
}
