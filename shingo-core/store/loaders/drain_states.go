package loaders

import (
	"errors"
	"fmt"

	"shingo/protocol"
)

// DrainStates is the part-less carrier states an unloader drains from its
// inbound source beside its fulls (why: dispatch.DrainLoader's file doc): a set
// over protocol.CarrierState, one box each on the loader page. The four columns
// become the value in one place (drainStatesOf, from scanLoader) and go back
// through columns, so no reader threads four booleans. Core reads it: the pull,
// the engine's window pulls and the save's LoaderService.checkDrains. It is not
// on LoaderInfo. The empty set (nil), the Go zero value, drains nothing.
type DrainStates []protocol.CarrierState

// Drainable is every state a box may tick, in the order the columns are
// declared and the page draws the boxes. A loaded cart is a full (the
// unloader's job already, and not a box); a bare marker is stage 2's, moved by
// its own pull (bins.ListBareInGroup).
var Drainable = [...]protocol.CarrierState{
	protocol.CarrierEmpty, protocol.CarrierTopsAndBottoms, protocol.CarrierLeftover, protocol.CarrierUnverified,
}

// ErrNotDrainable refuses a state no box drains.
var ErrNotDrainable = errors.New("an unloader drains empty, tops & bottoms, leftover or unverified carts")

// NewDrainStates is the set naming states, in Drainable's order and each once.
// A state no box drains (loaded, bare, or a value that is no state) is refused
// with its name (ErrNotDrainable), so a request cannot store a box the page
// does not have.
func NewDrainStates(states []protocol.CarrierState) (DrainStates, error) {
	var cols [len(Drainable)]bool
	for _, s := range states {
		i := drainableIndex(s)
		if i < 0 {
			return nil, fmt.Errorf("%w, not %q", ErrNotDrainable, s)
		}
		cols[i] = true
	}
	return drainStatesOf(cols), nil
}

// Ticked is the set as the text array the pull binds for
// helpers.CarrierStateSQL = ANY($n).
func (d DrainStates) Ticked() []string {
	out := make([]string, len(d))
	for i, s := range d {
		out[i] = string(s)
	}
	return out
}

// drainStatesOf is the set the four columns hold, in Drainable's order: the
// one place a row's booleans become the value.
func drainStatesOf(cols [len(Drainable)]bool) DrainStates {
	var out DrainStates
	for i, on := range cols {
		if on {
			out = append(out, Drainable[i])
		}
	}
	return out
}

// columns is the set as the four columns a write stores, in Drainable's order:
// drains_empty, drains_tops_bottoms, drains_leftover, drains_unverified.
func (d DrainStates) columns() [len(Drainable)]bool {
	var cols [len(Drainable)]bool
	for _, s := range d {
		if i := drainableIndex(s); i >= 0 {
			cols[i] = true
		}
	}
	return cols
}

func drainableIndex(s protocol.CarrierState) int {
	for i, x := range Drainable {
		if x == s {
			return i
		}
	}
	return -1
}
