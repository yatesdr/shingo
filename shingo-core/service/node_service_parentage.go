package service

import (
	"errors"

	"shingocore/store/nodes"
)

// IsParentCycle reports whether err is the store's refusal to create a parentage
// cycle, so an HTTP layer can answer 400 instead of 500 — the request is
// well-formed and the caller fixes it by choosing a different parent.
//
// It lives here because www may not import store packages (depguard's
// www-no-direct-store), and the alternative — matching on the error's text —
// is the kind of coupling that survives exactly until somebody improves the
// wording.
func IsParentCycle(err error) bool { return nodes.IsParentCycle(err) }

// IsSlotEnabledFollowsLane reports whether err is the store's refusal to
// switch one slot of a lane on or off, so an HTTP layer can answer 400
// instead of 500: the operator fixes it by switching the lane. It lives here,
// as IsParentCycle does, because www may not import store packages, and
// matching on the error's text would break when the wording improves.
// errors.Is, not a bare ==: the store wraps it with the node id.
func IsSlotEnabledFollowsLane(err error) bool {
	return errors.Is(err, nodes.ErrSlotEnabledFollowsLane)
}

// IsLaneUnmarked reports whether err is the store's refusal of a lane without a
// waiting spot (nodes.ErrLaneUnmarked), so an HTTP layer can answer 400: the
// person fixes it by giving the group its waiting spots.
func IsLaneUnmarked(err error) bool { return errors.Is(err, nodes.ErrLaneUnmarked) }

// IsNodeNameBlank reports whether err is the store's refusal of a node, group
// or lane with no name (nodes.ErrNameBlank), so an HTTP layer can answer 400:
// the person fixes it by giving the node a name.
func IsNodeNameBlank(err error) bool { return errors.Is(err, nodes.ErrNameBlank) }

// LaneDepthTaken is the database's words for two slots of one lane at one
// depth (nodes.LaneDepthTakenError), and whether err is that refusal, so an
// HTTP layer can answer 409 naming the lane and the slots.
func LaneDepthTaken(err error) (string, bool) {
	if taken, ok := errors.AsType[*nodes.LaneDepthTakenError](err); ok {
		return taken.Detail, true
	}
	return "", false
}
