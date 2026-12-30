package engine

import (
	"errors"
	"fmt"

	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/store/processes"
)

// auto_reorder_switch.go — a person's switch for a line's auto-reorder: the
// line's setting (Process.AutoReorderOff), read by both keepers; off stops both
// at every position. A flip writes nothing at the positions, so a person's
// hold there outlives it. Flipped from Processes, and from the station where an
// engineer allows it; every flip is recorded (auto_reorder_flips). Turning it
// on is refused on a line with no counter configured (the idle rule reads it),
// or one whose counter has not read since boot (readSinceBoot). Off needs none.
// PIN: TestFlipAutoReorder_TheSwitchWritesNothingIntoTheRows, TestFlipAutoReorder_TheRefusals

// ErrAutoReorderNoCounter refuses turning auto-reorder on, at the switch or
// on a claim in Processes, for a line with no counter configured.
var ErrAutoReorderNoCounter = errors.New("auto-reorder needs this line's production counter: set its PLC and tag, and enable it, in Settings first")

// ErrAutoReorderSwitchHidden refuses a flip from a station whose line does not
// show the switch.
var ErrAutoReorderSwitchHidden = errors.New("this line's auto-reorder switch is not shown on the station; it is flipped in Processes")

// FlipAutoReorder flips a line's auto-reorder on or off, by who, from source
// (domain.FlipFromProcesses or FlipFromStation).
func (e *Engine) FlipAutoReorder(processID int64, on bool, by, source string) error {
	p, err := e.db.GetProcess(processID)
	if err != nil || p == nil {
		return fmt.Errorf("process %d: not found", processID)
	}
	if source == domain.FlipFromStation && !p.AutoReorderSwitchHMI {
		return ErrAutoReorderSwitchHidden
	}
	if on {
		if !counterWired(p) {
			return ErrAutoReorderNoCounter
		}
		if !e.stationHealth.readSinceBoot(p.CounterPLCName, p.CounterTagName) {
			return fmt.Errorf("production counter %s cannot be read now; auto-reorder stays off until it reads", p.CounterTagName)
		}
	}
	if err := processes.FlipAutoReorder(e.db.DB, processID, on, by, source, clock.Now()); err != nil {
		return err
	}
	word := "off"
	if on {
		word = "on"
	}
	e.logFn("auto-reorder: process %s switched %s by %s from %s", p.Name, word, by, source)
	e.nudgeBoards()
	return nil
}

// armingFindings refuses a save that turns a claim's auto-reorder on in a line
// with no counter configured (ErrAutoReorderNoCounter), one finding per cell.
// The turn is refused; a claim already armed saves as it is. A loader's claim
// is not asked for by the sweep, so its flag arms nothing and is not refused.
// PIN: TestArming_ProcessesRefusesTurningItOnWithNoCounter
func armingFindings(process *processes.Process, draft flowDraft) []domain.NodeFinding {
	if counterWired(process) {
		return nil
	}
	var out []domain.NodeFinding
	for _, c := range draft.cells {
		if !armsAutoReorder(c) || c.claim.IsLoaderNode() {
			continue
		}
		out = append(out, domain.NodeFinding{
			CoreNodeName: c.cell.CoreNodeName, Side: flowspec.SideTo, Field: flowspec.AutoReorder,
			Severity: domain.SeverityError, Message: ErrAutoReorderNoCounter.Error(),
		})
	}
	return out
}

// armsAutoReorder reports whether a saved cell turns its claim's auto-reorder
// on: on in the draft, off or absent before.
func armsAutoReorder(c flowDraftCell) bool {
	return c.claim.AutoReorder && (c.prior == nil || !c.prior.AutoReorder)
}
