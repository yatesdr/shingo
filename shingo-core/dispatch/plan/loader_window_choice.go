package plan

import (
	"database/sql"
	"errors"

	"shingocore/store/loaders"
)

// LoaderWindowsDB is what the loader window choice reads beyond the capacity
// gate: whether another order's slot reservation speaks for a window, and
// whether a carrier has already been asked for at it.
type LoaderWindowsDB interface {
	CapacityDB
	SlotSpokenForByStranger(nodeID, ownerID int64) (bool, error)
	CountLiveCarrierRequestsByDeliveryNode(deliveryNode, intent string) (int, error)
}

// LoaderWindows is a loader replenishment's window choice: the windows to
// ask at, in target order, and why each window passed over was passed over.
type LoaderWindows struct {
	// Chosen is where one carrier each is asked for.
	Chosen []loaders.Target
	// HeldBy names each window that cannot take a carrier now: the capacity
	// verdict's cause, "window-reserved", "window-order-open" or
	// "window-check-failed".
	HeldBy map[string]string
	// Targets and Budget are the loader's delivery targets and never-2N budget,
	// for the decision record.
	Targets, Budget int
	// ReadErrs are the reads that failed, by window. Each such window is held,
	// not chosen, and says nothing of what stands there.
	ReadErrs map[string]error
}

// LoaderWindows chooses where a loader's replenishment asks, up to want
// carriers: the loader's delivery targets in order (loaders.DeliveryTargets
// returns a budget equal to its target count, so the walk is the bound), each
// gated now by the capacity verdict, by another order's slot reservation (a
// window is one carrier's at a time, and the asks and window pulls hold their
// window from their issue), and by an open ask of the same intent from any
// origin (orders.CountLiveCarrierRequestsByDeliveryNode). That count is of
// asks, not arrivals: a swap's evac names a home without asking for a carrier
// (TestComingVectors_TheWindowReadersAgree's doc has the deadlock). It writes
// nothing, and an unreadable check holds the window.
func (p *Planner) LoaderWindows(in loaders.DeliveryTargetsInput, want int, intent string) LoaderWindows {
	defer observe(p.db, "loader-windows")()
	targets, budget := loaders.DeliveryTargets(in)
	w := LoaderWindows{HeldBy: map[string]string{}, Targets: len(targets), Budget: budget}
	if len(targets) == 0 || budget <= 0 {
		return w
	}
	for _, t := range targets {
		if len(w.Chosen) >= want {
			break
		}
		// No order of ours exists yet to exclude: that is the whole difference
		// between deciding and retrying.
		if blocked, v := DropoffCapacity(p.db, t.NodeName, 0); blocked {
			if v.Err != nil {
				w.heldUnread(t.NodeName, v.Err)
			}
			w.HeldBy[t.NodeName] = string(v.Cause)
			continue
		}
		if held, err := p.windowReserved(t.NodeName); err != nil || held {
			if err != nil {
				w.heldUnread(t.NodeName, err)
			} else {
				w.HeldBy[t.NodeName] = "window-reserved"
			}
			continue
		}
		live, err := p.db.CountLiveCarrierRequestsByDeliveryNode(t.NodeName, intent)
		if err != nil {
			w.heldUnread(t.NodeName, err)
			continue
		}
		if live > 0 {
			w.HeldBy[t.NodeName] = "window-order-open"
			continue
		}
		w.Chosen = append(w.Chosen, t)
	}
	return w
}

// windowReserved reports whether another order's slot reservation speaks for the
// window: one node read and one reservation read. No pull exists yet, so
// nobody is exempt (owner 0); a name that resolves to no node passes, as the
// capacity verdict passes it, so the dispatch produces the real error.
func (p *Planner) windowReserved(name string) (bool, error) {
	node, err := p.db.GetNodeByDotName(name)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && node == nil:
		return false, nil
	case err != nil:
		return false, err
	}
	return p.db.SlotSpokenForByStranger(node.ID, 0)
}

// heldUnread holds a window whose occupancy could not be read: fail closed.
func (w *LoaderWindows) heldUnread(name string, err error) {
	w.HeldBy[name] = "window-check-failed"
	if w.ReadErrs == nil {
		w.ReadErrs = map[string]error{}
	}
	w.ReadErrs[name] = err
}
