//go:build !sim

package simulator

import "shingocore/fleet"

// cancelRefused is the CancelOrder injection hook. The refusal toggle lives on
// the sim driver (deck_sim.go) and exists only under -tags sim; every other
// build answers false, so the hook is off there.
func (s *SimulatorBackend) cancelRefused() bool { return false }

// createRefused is the CreateOrder injection hook, false outside -tags sim.
func (s *SimulatorBackend) createRefused() bool { return false }

// appendTimeout is the ReleaseOrder injection hook, a timeout the fleet answers
// to an append (deck_sim.go). Outside -tags sim it takes the blocks and answers
// nil, so ReleaseOrder is unchanged there.
// PIN: TestAppendTimeout_NoHookOutsideASimBuild
func (s *SimulatorBackend) appendTimeout(string, []fleet.OrderBlock, bool) (take bool, err error) {
	return true, nil
}

// acceptHeld is the hook that takes a segment repeating a block id the order
// holds (deck_sim.go). Outside -tags sim it answers false, so ReleaseOrder
// refuses the segment there.
// PIN: TestAcceptHeld_NoHookOutsideASimBuild
func (s *SimulatorBackend) acceptHeld(string, []fleet.OrderBlock, error) bool { return false }
