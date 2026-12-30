package engine

import (
	"encoding/json"
	"fmt"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
)

// containment_feed.go — the Edge's copy of Core's containment feed.
//
// Core sends the whole containment state (flags, held bins, what stands at each
// containment destination) on containment.snapshot: broadcast after a known
// containment write, and to this Edge alone when its heartbeat quotes a digest
// Core no longer has. The Edge holds the last snapshot in memory for readers and
// its JSON in feed_copy, so the containment page renders with no call to Core
// and still renders, "as of" its time, after a restart with Core unreachable.

// ApplyContainmentSnapshot takes a snapshot Core sent. The copy readers see is
// replaced, then the digest and body are held — only after the apply, so a
// snapshot that could not be applied leaves the old digest and Core sends
// again. A new digest fires EventContainmentUpdated; an identical re-send only
// moves the received time.
func (e *Engine) ApplyContainmentSnapshot(snap protocol.ContainmentSnapshot) error {
	if snap.Digest == "" {
		return fmt.Errorf("containment snapshot carries no digest")
	}
	body, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("encode containment snapshot: %w", err)
	}
	changed := e.copies.SetContainment(&snap)
	e.dropEndedHoldRefusals()
	e.copies.Hold(protocol.FeedContainment, snap.Digest, string(body))
	if changed {
		e.Events.Emit(Event{
			Type:      EventContainmentUpdated,
			Timestamp: clock.Now(),
			Payload:   ContainmentUpdatedEvent{Digest: snap.Digest},
		})
	}
	return nil
}

// LocalContainment is the containment state as this Edge holds it: Core's last
// snapshot with the time it arrived and the time Core last confirmed it. false
// when nothing is held yet. Read-only, and nothing is withheld for age: the
// screens show the time beside the value instead.
func (e *Engine) LocalContainment() (*ContainmentState, bool) {
	snap := e.copies.Containment()
	if snap == nil {
		return nil, false
	}
	received, confirmed, restored := e.FeedTimes(protocol.FeedContainment)
	presses, said := map[int64]*domain.TilePress{}, e.asks.tilePresses()
	for _, r := range snap.HeldBins {
		if p := said[binPlace(r.BinID)]; p != nil {
			presses[r.BinID] = p
		}
	}
	return &ContainmentState{
		Presses:      presses,
		Refused:      e.refusedButtons(),
		Containment:  snap.Flags,
		HeldBins:     snap.HeldBins,
		Destinations: snap.Destinations,
		ReceivedAt:   received,
		ConfirmedAt:  confirmed,
		Restored:     restored,
	}, true
}

// dropEndedHoldRefusals forgets Core's refusal of an UNHOLD once the bin is off
// the held list, so a later hold of the bin does not show it.
func (e *Engine) dropEndedHoldRefusals() {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	e.asks.dropLocked(func(p *press) bool {
		if p.kind != protocol.AskQualityHold || !p.answered {
			return false
		}
		_, still, _ := e.copies.HeldBin(p.BinID)
		return !still
	})
}

// containmentForDecision is the containment copy for a decision about node, when
// it may be decided from (corecopy.Copies.ActableContainment), and a
// *BinsNotCurrent naming node otherwise. A copy kept across a restart is not
// actable until an ack confirms it. Memory only.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (e *Engine) containmentForDecision(node string) (*protocol.ContainmentSnapshot, error) {
	snap, why := e.copies.ActableContainment()
	if snap == nil {
		return nil, &BinsNotCurrent{Node: node, Why: why}
	}
	return snap, nil
}
