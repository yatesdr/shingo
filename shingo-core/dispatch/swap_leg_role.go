package dispatch

import (
	"encoding/json"

	"shingo/protocol"
)

// legTakesLineBin and legPlacesLineBin decide a swap leg's role from its own
// steps, not from geometry: Core's delivery_node is derived from the steps and
// names where the robot ends, not where a bin rests (docs/data-model.md,
// "delivery_node"). They are complements of protocol.PlacesBinAt, not copies:
// PlacesBinAt asks whether a leg leaves a bin at the node (supply),
// legTakesLineBin whether it lifts the node's bin and puts none back (evac), so
// a two_robot evac is true here and false there. A self-contained leg, lifting
// the line's bin and setting one down in the same trip, is false to both;
// which legs have which shape, and why the moot arm's reading of that false is
// safe, is docs/data-model.md, "Swap leg roles".

// legTakesLineBin reports whether the leg lifts the line node's bin and does
// not put one back: a pickup at processNode with no dropoff there, the evac
// shape.
func legTakesLineBin(steps []resolvedStep, processNode string) bool {
	if processNode == "" {
		return false
	}
	tookBin := false
	for _, s := range steps {
		if s.Node != processNode {
			continue
		}
		switch s.Action {
		case protocol.ActionPickup:
			tookBin = true
		case protocol.ActionDropoff:
			return false // it puts a bin back on the line — not an evac
		}
	}
	return tookBin
}

// legPlacesLineBin reports whether the leg sets a bin onto the line node and
// does not also lift one off: a dropoff at processNode with no pickup there,
// the filler shape (a supply or an index leg).
func legPlacesLineBin(steps []resolvedStep, processNode string) bool {
	if processNode == "" {
		return false
	}
	placedBin := false
	for _, s := range steps {
		if s.Node != processNode {
			continue
		}
		switch s.Action {
		case protocol.ActionDropoff:
			placedBin = true
		case protocol.ActionPickup:
			return false // it also lifts the line's bin — evac / self-contained, not a pure filler
		}
	}
	return placedBin
}

// decodeSteps parses a stored steps_json. Returns nil (and false) when the steps
// cannot be read — callers must decide what "unknown shape" means for them
// rather than silently treating it as a particular role.
func decodeSteps(stepsJSON string) ([]resolvedStep, bool) {
	if stepsJSON == "" {
		return nil, false
	}
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		return nil, false
	}
	return steps, true
}
