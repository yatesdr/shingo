package domain

import (
	"encoding/json"
	"slices"

	"shingo/protocol"
)

// station_steps.go — an order's stored plan as its station sees it. The
// station built the plan and keeps its own copy; Core's plan-change door
// (dispatch.repoint, store.DB.ChangePlan) tells it the plan again when what it
// sees of the plan changed.

// stationStepJSON is a stored plan step (dispatch/plan.Step) read for the
// station: the wire step's fields, which the stored step carries under the
// same names, and the group stamp.
type stationStepJSON struct {
	protocol.ComplexOrderStep
	Group string `json:"group,omitempty"`
}

// StationSteps is a stored plan (orders.steps_json) as the order's station sees
// it, with done (orders.steps_done, a position in the stored plan) as how many
// of those steps the fleet has finished:
//
//   - Core's own waits are left out (protocol.IsCoreWaitKind: a lane's, a
//     turn's, a vacate's), since the station never had them. A station wait
//     Core holds keeps its place: its kind is still the station's.
//   - A step Core resolved from a group names the group (its group stamp), as
//     the station named it: Core choosing a slot within it is not news to the
//     station, and a step Core moved elsewhere names where it went.
//   - Core's marks on a step (vacate stamps, held marks, a lane's identity) are
//     not part of the wire step and are not read.
//
// The station's purpose on a wait (ComplexOrderStep.Purpose) is not stored by
// Core and is never set here. A text that is not a plan reads as no steps.
// PIN: TestStationSteps_LeavesOutCoresWaitsAndNamesTheGroup
func StationSteps(stepsJSON string, done int) protocol.OrderSteps {
	out := protocol.OrderSteps{Steps: []protocol.ComplexOrderStep{}}
	if stepsJSON == "" || stepsJSON[0] != '[' {
		return out
	}
	var raw []stationStepJSON
	if json.Unmarshal([]byte(stepsJSON), &raw) != nil {
		return out
	}
	for i, s := range raw {
		if s.Action == protocol.ActionWait && protocol.IsCoreWaitKind(s.WaitKind) {
			continue
		}
		step := s.ComplexOrderStep
		if s.Group != "" {
			step.Node = s.Group
		}
		out.Steps = append(out.Steps, step)
		if i < done {
			out.Done++
		}
	}
	return out
}

// SameStationSteps reports whether a station holding a sees nothing new in b.
func SameStationSteps(a, b protocol.OrderSteps) bool {
	return a.Done == b.Done && slices.Equal(a.Steps, b.Steps)
}
