//go:build sim

package engine

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"shingoedge/config"
	"shingoedge/release"
)

// sim_changeover.go: the sim operator runs a scheduled changeover
// (sim.operators.changeovers) the way a person at the station does, through the
// doors the buttons use: START (StartProcessChangeover), each RELEASE the tile
// offers (runRelease, with the changeover's purpose where the tile shows one),
// and CUTOVER (CompleteProcessProductionCutover) once the gate reads complete
// with no blockers. It reads what the screen reads and writes nothing itself.
// A refusal is read as a person reads it: "a carrier is on its way" is waited
// out and START pressed on the next sweep; "order N is staged" has that order
// released, then START again; anything else names nothing to do from the
// screen, so it is logged once and the changeover left.

type coState int

const (
	coWaiting coState = iota // not yet started
	coStarted                // START accepted; waiting for the gate
	coDone                   // cut over
	coLeft                   // refused with nothing to wait for, or ended by someone else
)

// changeoverRun is one scheduled changeover and where the operator is with it.
// Read and written by the reconcile goroutine only.
type changeoverRun struct {
	cfg     config.SimChangeover
	state   coState
	readyAt time.Time // the sweep that first read can_complete with no blockers
	said    string    // the last refusal logged, so each is logged once
}

func newChangeoverRuns(cfg []config.SimChangeover) []changeoverRun {
	runs := make([]changeoverRun, len(cfg))
	for i, c := range cfg {
		runs[i] = changeoverRun{cfg: c}
	}
	return runs
}

// driveChangeovers is one sweep of the scheduled changeovers, in order: a
// changeover for a process starts only once every earlier one for that process
// is done or left.
func (op *simOperator) driveChangeovers() {
	now := op.clk.Now()
	for i := range op.changeovers {
		r := &op.changeovers[i]
		switch r.state {
		case coWaiting:
			if now.Sub(op.startedAt) < r.cfg.At || op.earlierOpen(i) {
				continue
			}
			op.pressStart(r)
		case coStarted:
			op.pressCutoverWhenReady(r, now)
		}
	}
}

func (op *simOperator) earlierOpen(i int) bool {
	for j := 0; j < i; j++ {
		p := op.changeovers[j]
		if p.cfg.Process == op.changeovers[i].cfg.Process && (p.state == coWaiting || p.state == coStarted) {
			return true
		}
	}
	return false
}

// resolve finds the process and the style by name, as the station's picker
// lists them.
func (op *simOperator) resolve(c config.SimChangeover) (processID, styleID int64, ok bool) {
	procs, err := op.e.db.ListProcesses()
	if err != nil {
		return 0, 0, false
	}
	for _, p := range procs {
		if p.Name != c.Process {
			continue
		}
		styles, err := op.e.db.ListStylesByProcess(p.ID)
		if err != nil {
			return 0, 0, false
		}
		for _, s := range styles {
			if s.Name == c.ToStyle {
				return p.ID, s.ID, true
			}
		}
	}
	return 0, 0, false
}

var stagedBlocker = regexp.MustCompile(`order (\d+) is staged`)

func (op *simOperator) pressStart(r *changeoverRun) {
	pid, sid, ok := op.resolve(r.cfg)
	if !ok {
		op.leave(r, "no process "+r.cfg.Process+" with a style "+r.cfg.ToStyle)
		return
	}
	if co, err := op.e.db.GetActiveProcessChangeover(pid); err == nil && co != nil {
		if co.ToStyleID == sid {
			r.state = coStarted // already under way (a restart mid-changeover)
			return
		}
		op.say(r, "another changeover is active on "+r.cfg.Process+"; waiting")
		return
	}
	co, err := op.e.StartProcessChangeover(pid, sid, "sim-operator", "")
	if err == nil {
		r.state, r.said = coStarted, ""
		op.e.logFn("[sim] operator started changeover %d: %s to %s", co.ID, r.cfg.Process, r.cfg.ToStyle)
		return
	}
	msg := err.Error()
	staged := stagedBlocker.FindAllStringSubmatch(msg, -1)
	switch {
	case strings.Contains(msg, "a carrier is on its way") || len(staged) > 0:
		op.say(r, "START refused, waiting it out: "+msg)
		for _, m := range staged {
			if id, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				op.pressReleaseNow(id)
			}
		}
	default:
		op.leave(r, "START refused with nothing to wait for: "+msg)
	}
}

// pressCutoverWhenReady presses CUTOVER once the gate has read can_complete with
// no blockers for the operator's reaction time.
func (op *simOperator) pressCutoverWhenReady(r *changeoverRun, now time.Time) {
	pid, sid, ok := op.resolve(r.cfg)
	if !ok {
		op.leave(r, "the process or style is gone")
		return
	}
	co, err := op.e.db.GetActiveProcessChangeover(pid)
	if err != nil || co == nil {
		if p, perr := op.e.db.GetProcess(pid); perr == nil && p.ActiveStyleID != nil && *p.ActiveStyleID == sid {
			r.state = coDone
			op.e.logFn("[sim] operator: changeover of %s to %s finished without it", r.cfg.Process, r.cfg.ToStyle)
			return
		}
		op.leave(r, "the changeover ended without a cutover (cancelled)")
		return
	}
	can, blockers, err := op.e.ChangeoverGateStatus(pid)
	if err != nil || !can || len(blockers) > 0 {
		r.readyAt = time.Time{}
		return
	}
	if r.readyAt.IsZero() {
		r.readyAt = now
		return
	}
	if now.Sub(r.readyAt) < op.swapReleaseDelay() {
		return
	}
	if err := op.e.CompleteProcessProductionCutover(pid); err != nil {
		r.readyAt = time.Time{}
		op.say(r, "CUTOVER refused, looking again: "+err.Error())
		return
	}
	r.state, r.said = coDone, ""
	op.e.logFn("[sim] operator cut changeover %d over: %s is on %s", co.ID, r.cfg.Process, r.cfg.ToStyle)
}

func (op *simOperator) say(r *changeoverRun, msg string) {
	if r.said != msg {
		r.said = msg
		op.e.logFn("[sim] operator, changeover of %s to %s: %s", r.cfg.Process, r.cfg.ToStyle, msg)
	}
}

func (op *simOperator) leave(r *changeoverRun, why string) {
	r.state = coLeft
	op.e.logFn("[sim] operator leaves the changeover of %s to %s: %s", r.cfg.Process, r.cfg.ToStyle, why)
}

// changeoverRelease is the changeover RELEASE the node's tile draws and what
// it offers, read from the view's own offers (StationService.NodeReleaseOffers,
// decided against the tile's claim, service.OfferClaim) as the station screen
// reads them (operator-modal.js
// changeoverReleasePurpose): the first purpose a leg is parked at that the
// view offers a changeover RELEASE of. ok is false where the tile shows its
// ordinary RELEASE, or the offers cannot be read (the sweep looks again).
// PIN: TestReleaseOffers_TheViewOffersWhatTheDoorDecides
func (op *simOperator) changeoverRelease(nodeID int64) (purpose release.Purpose, offer release.Offer, ok bool) {
	purposes, _, err := op.e.stationService.NodeReleaseOffers(nodeID)
	if err != nil {
		op.e.debugFn("[sim] operator: node %d's release offers unread: %v", nodeID, err)
		return "", release.Offer{}, false
	}
	for _, p := range purposes {
		if p.Ready && p.Offer != nil {
			return release.Purpose(p.Purpose), *p.Offer, true
		}
	}
	return "", release.Offer{}, false
}

// releaseOffer is what one of the node's other releases offers, by the key the
// station's button carries ("pair", or an order's ID), read as
// changeoverRelease reads it. ok is false where it cannot be read.
func (op *simOperator) releaseOffer(nodeID int64, key string) (release.Offer, bool) {
	_, offers, err := op.e.stationService.NodeReleaseOffers(nodeID)
	if err != nil {
		op.e.debugFn("[sim] operator: node %d's release offers unread: %v", nodeID, err)
		return release.Offer{}, false
	}
	offer, ok := offers[key]
	return offer, ok
}
