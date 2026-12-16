//go:build sim

package simrig

import (
	"fmt"
	"strings"
)

// poll.go: the mid-poll kill rig (ActionKillMidPoll). The engine tells the
// rig when a counted poll's transaction begins and when its count returns
// (engine/poll_rig_sim.go: PollBegun, PollEnded), and the store's statement
// counter asks it before each statement the database is sent and before each
// commit (Statement, installed by the sim build's openDatabase). The store
// holds one connection, so while a poll's transaction is open every
// statement the counter sees is the poll's. A rig armed mid-poll counts from
// the next poll.

// pollRun is the counted poll a kill-mid-poll rig is counting: the rig, what
// the poll reads, and the statements it has sent.
type pollRun struct {
	st   *Status
	what string
	sent int
}

// pollSpec fills and checks a kill-mid-poll rig's spec: its kind is the
// counted poll, and it kills after a statement, 1 or more.
func pollSpec(spec *Spec) error {
	if spec.Kind != "" && spec.Kind != KindCountedPoll {
		return fmt.Errorf("a kill-mid-poll rig acts on the counted poll, not kind %q", spec.Kind)
	}
	if spec.Node != "" || spec.Bin != 0 || spec.Order != "" {
		return fmt.Errorf("a kill-mid-poll rig takes no node, bin or order")
	}
	if spec.Statement < 1 {
		return fmt.Errorf("statement %d: want 1 or more (the poll's statements sent before the kill)", spec.Statement)
	}
	spec.Kind = KindCountedPoll
	return nil
}

// PollBegun says a counted poll's transaction has begun: what names the
// point or counter it reads. The first live kill-mid-poll rig counts it.
func (r *Rig) PollBegun(what string) {
	if r.pollLive.Load() == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.poll = nil
	for _, st := range r.rigs {
		if st.Spec.Action == ActionKillMidPoll && !st.Done {
			r.poll = &pollRun{st: st, what: what}
			return
		}
	}
}

// PollEnded says the counted poll's count returned, committed or rolled back:
// statements from here are no poll's.
func (r *Rig) PollEnded() {
	if r.pollLive.Load() == 0 {
		return
	}
	r.mu.Lock()
	r.poll = nil
	r.mu.Unlock()
}

// Statement is the store's statement fault (store.QueryCounter.SetFault):
// asked before each statement and each commit (query "COMMIT"), on the
// goroutine that sends it. Before statement Statement+1 of a counted poll a
// rig counts, it logs the firing and exits KillExitCode, the transaction
// uncommitted. A poll that commits first is counted short, once logged. It
// fails no statement.
func (r *Rig) Statement(query string) error {
	if r.pollLive.Load() == 0 {
		return nil
	}
	r.mu.Lock()
	p := r.poll
	if p == nil {
		r.mu.Unlock()
		return nil
	}
	p.sent++
	if p.sent > p.st.Spec.Statement {
		p.st.Fired, p.st.Done = 1, true
		r.pollLive.Add(-1)
		r.poll = nil
		st := *p.st
		r.mu.Unlock()
		r.logf("%s kill-mid-poll #%d fired: the counted poll of %s sent %d statements and none committed; "+
			"killed before %s; the Edge exits %d", LogPrefix, st.ID, p.what, st.Spec.Statement, statementText(query), KillExitCode)
		r.exit(KillExitCode)
		return nil
	}
	short := query == "COMMIT"
	if short {
		p.st.Short++
		r.poll = nil
	}
	st := *p.st
	r.mu.Unlock()
	if short && st.Short == 1 {
		r.logf("%s kill-mid-poll #%d: the counted poll of %s committed after %d statements, before statement %d; "+
			"it waits for a poll that reaches it", LogPrefix, st.ID, p.what, p.sent-1, st.Spec.Statement+1)
	}
	return nil
}

// statementText is a statement as a log line names it: its SQL, its spaces
// collapsed, cut at 80 characters.
func statementText(query string) string {
	s := strings.Join(strings.Fields(query), " ")
	if len(s) > 80 {
		s = s[:80] + "..."
	}
	return s
}
