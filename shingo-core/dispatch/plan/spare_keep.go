package plan

import (
	"fmt"

	"shingo/protocol"
)

// spare_keep.go: what a kept spot needs, decided from what Core's rows say of it.

// SpotFacts is a kept spot as Core's rows have it, read once under the scan lock.
type SpotFacts struct {
	Spot string
	// Fill is that a line keeps a bin there and one may be brought.
	Fill bool
	// Bin is the bin standing there, nil for a bare spot.
	Bin *SpotBin
	// Orders are the live orders with something still to do there.
	Orders []SpotOrder
}

// SpotBin is the bin standing on a kept spot.
type SpotBin struct {
	Label string
	// Right is that the line's fetch would take it, whoever holds it now.
	Right bool
	// Held is that an order holds it.
	Held bool
	// Failed is that its last take-home ended without taking it.
	Failed bool
}

// SpotOrder is what one live order still has to do at a kept spot.
type SpotOrder struct {
	// Sent is that it is past Core's queue: a robot may be on its way.
	Sent bool
	// Brings is that it is a plain order bringing the spot the very bin asked for.
	Brings bool
	// SetsDown is that it will set a bin down there; NeedsBin, that it or its
	// partner lifts one there first.
	SetsDown, NeedsBin bool
	// Takes is that it will lift the bin standing there; Away, that it carries it
	// off, not to the line.
	Takes, Away bool
	// Stands is that its robot stands there with a bin it lifted there.
	Stands bool
}

// SpotAct is what Core does for a kept spot.
type SpotAct int

const (
	SpotLeave    SpotAct = iota // nothing
	SpotTakeHome                // the bin standing there goes home
	SpotBring                   // one bin is fetched to it
)

// KeepSpot is what a kept spot needs now, and the operator's sentence when Core
// does nothing for a spot that is not right. The sentence names no order: the
// station shows it as it comes, and its orders go by the station's own numbers.
//
// A wrong bin goes home past an order still queued to set down there, since that
// order waits for the bin to go; one a robot may be on its way for holds it. A
// bare spot is filled once nothing is still to set down there. A queued order
// that needs a bin there first holds nothing back: its lift waits for one. A
// bare spot that is not to be filled is not done with while a bin is still
// coming to it, so that is said: the station forgets a spot with nothing to say.
// PIN: TestKeepSpot
func KeepSpot(f SpotFacts) (SpotAct, string) {
	if f.Bin != nil {
		return f.standing()
	}
	if !f.Fill {
		for _, o := range f.Orders {
			if o.SetsDown {
				return SpotLeave, f.busy(o)
			}
		}
		return SpotLeave, ""
	}
	for _, o := range f.Orders {
		if o.Brings {
			return SpotLeave, ""
		}
	}
	for _, o := range f.Orders {
		if o.Sent || (o.SetsDown && !o.NeedsBin) {
			return SpotLeave, f.busy(o)
		}
	}
	return SpotBring, ""
}

// standing is KeepSpot with a bin on the spot.
func (f SpotFacts) standing() (SpotAct, string) {
	b := f.Bin
	for _, o := range f.Orders {
		switch {
		case b.Right && o.Takes && o.Away, !b.Right && o.Takes:
			return SpotLeave, fmt.Sprintf("An order is taking bin %s off %s.", b.Label, f.Spot)
		case !b.Right && o.Sent:
			return SpotLeave, f.busy(o)
		}
	}
	switch {
	case b.Right:
		return SpotLeave, ""
	case b.Held:
		return SpotLeave, fmt.Sprintf("An order holds bin %s on %s.", b.Label, f.Spot)
	case b.Failed:
		return SpotLeave, protocol.StuckBin{Label: b.Label, Spot: f.Spot, Why: protocol.StuckNotTaken}.Say()
	}
	return SpotTakeHome, ""
}

// busy says what an order still to work at the spot is doing there.
func (f SpotFacts) busy(o SpotOrder) string {
	switch {
	case o.Stands:
		return fmt.Sprintf("A robot is still at %s.", f.Spot)
	case o.SetsDown:
		return fmt.Sprintf("An order is still bringing a bin to %s.", f.Spot)
	}
	return fmt.Sprintf("A robot is still on its way to %s.", f.Spot)
}
