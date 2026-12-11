package engine

import (
	"database/sql"
	"errors"
	"fmt"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// process_delete.go: deleting a process ends its demands, out loud. The
// process's episodes are closed through Engine.closeEpisode (the one close
// writer: state on the outbox, then the open row deleted), so Core hears each
// close rather than finding them later as unattributed. The composition
// (refuse, close, delete) lives on the engine because engine imports service
// and www may not import the store. The order is close, then delete: each
// node through Engine.RetireNode (its episodes, piles and runtime row, as the
// station editor removes one), then the process's own episodes, then the row;
// a close that fails to enqueue refuses the delete, and a retry finishes.
// Every statement runs before processes.Delete's transaction (one connection).
// PIN: TestDeleteProcess_ClosesEveryOpenEpisode, TestDeleteProcess_RefusesWhenTheCloseCannotBeEnqueued, TestDeleteProcess_ThroughTheEngineLeavesNoOrphan

// DeleteProcess deletes a process and closes the demand episodes it owns.
//
// The close is `claim_removed`: the need did not recover, it stopped being
// asked — which is exactly what deleting the process that was asking does. It is
// `notification` rather than `sweep` because something told us; the operator's
// delete is the event.
func (e *Engine) DeleteProcess(id int64) error {
	// The name is read here rather than through processName, which collapses
	// two answers into "": a missing row is a double-click (no error), and a
	// read that failed refuses, since without the name the episodes cannot be
	// found.
	proc, err := processes.Get(e.db.DB, id)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && proc.DeletedAt != nil:
		return nil
	case err != nil:
		return fmt.Errorf("delete process %d: read name: %w", id, err)
	}

	// Every node goes through the node retire: its episodes, its piles and
	// their levels, its runtime row. Stops at the first failure — the process
	// stays and the retry finishes the job.
	nodes, err := e.db.ListProcessNodesByProcess(id)
	if err != nil {
		return fmt.Errorf("delete process %d: list nodes: %w", id, err)
	}
	for i := range nodes {
		if err := e.RetireNode(nodes[i].ID); err != nil {
			return fmt.Errorf("delete process %d: %w", id, err)
		}
	}
	// Its station counters go with it, their tags unpublished where the Edge
	// published them: a row left behind keeps its tag refused for every
	// process (one counter per PLC tag).
	lcs, err := e.db.ListLineCounters(id)
	if err != nil {
		return fmt.Errorf("delete process %d: list station counters: %w", id, err)
	}
	for _, lc := range lcs {
		if err := e.DeleteStationCounter(lc.ID); err != nil {
			return fmt.Errorf("delete process %d: %w", id, err)
		}
	}

	if proc.Name == "" {
		// An episode key built on an empty process names no place, and a list
		// keyed on "" would match every other episode whose process could not be
		// resolved. Closing those would end demands belonging to processes that
		// are still running, so this closes nothing and says so. The delete
		// proceeds: refusing it would leave a process nobody can remove.
		e.logFn("demand_episode: process %d has an empty name — deleting it without closing any "+
			"episode. A list keyed on an empty process would match other processes' unresolved "+
			"episodes, and closing those would end demands that are still being asked.", id)
	} else if err := e.closeProcessEpisodes(proc.Name); err != nil {
		return err
	}

	e.unpublishProcessTags(proc)
	if e.catidMon != nil {
		e.catidMon.forget(id)
	}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	return e.processService.Delete(id)
}

// closeProcessEpisodes closes every episode still open for a process name,
// through the ordinary close writer; after the node retires these are the
// process's own (an origin that names no live node). It runs at delete only.
// It stops at the first failure, and the delete is refused with it: episodes
// closed before stay closed (their closes are on the outbox), and the process
// stays for a retry, rather than lose a close whose open row is deleted.
func (e *Engine) closeProcessEpisodes(name string) error {
	open, err := e.db.ListOpenDemandOriginsForProcess(name)
	if err != nil {
		return fmt.Errorf("delete process %q: list open episodes: %w", name, err)
	}
	for i := range open {
		ep := &open[i]
		e.logFn("demand_episode: process %q is being deleted — closing origin=%s key=%s kind=%s",
			name, ep.OriginID, ep.EpisodeKey, ep.Kind)
		if err := e.closeEpisode(ep.EpisodeKey, protocol.CloseReasonClaimRemoved, protocol.ClosedByNotification); err != nil {
			return fmt.Errorf("delete process %q: %w", name, err)
		}
	}
	return nil
}
