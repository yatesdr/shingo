package messaging

import (
	"fmt"
	"log"

	"shingo/protocol"
	"shingo/protocol/clock"
)

// buildContainmentSnapshot reads the whole containment state (FeedContainment;
// protocol/feeds.go has the rule) and digests it, in three statements whatever
// the number of destinations: the flags, the held bins, and every containment
// destination with its children and the bins standing there. Any read error
// fails the build: a digest of a partial read would confirm a copy nobody
// read. Empty lists are sent as [], never null.
// PIN: TestBuildContainmentSnapshot_ThreeStatements
func (s *CoreDataService) buildContainmentSnapshot() (*protocol.ContainmentSnapshot, error) {
	flags, err := s.db.ListPayloadContainment()
	if err != nil {
		return nil, fmt.Errorf("containment flags: %w", err)
	}
	held, err := s.db.ListHeldBins()
	if err != nil {
		return nil, fmt.Errorf("held bins: %w", err)
	}
	dests, err := s.db.ListContainmentDestinations()
	if err != nil {
		return nil, fmt.Errorf("containment destinations: %w", err)
	}
	snap := &protocol.ContainmentSnapshot{Flags: flags, HeldBins: held, Destinations: dests}
	if snap.Flags == nil {
		snap.Flags = []protocol.PayloadContainmentRow{}
	}
	if snap.HeldBins == nil {
		snap.HeldBins = []protocol.HeldBinRow{}
	}
	digest, err := protocol.ContainmentDigest(*snap)
	if err != nil {
		return nil, fmt.Errorf("containment digest: %w", err)
	}
	snap.Digest = digest
	return snap, nil
}

// ContainmentChanged is called after a known write to containment state (a
// flag set or cleared, a bin held or unheld, a diverted bin stamped on
// arrival). It drops the memo, rebuilds once and broadcasts the snapshot to
// every Edge; the rebuild is the memo's, so the next heartbeats compare against
// what was broadcast, and the broadcast is recorded as a push for each station
// that quotes the feed. A writer with no hook (a bin moved into a destination
// by an ordinary order) is caught by the heartbeat once the memo expires. An
// Edge older than this subject logs "no handler" and is otherwise unaffected.
// PIN: TestContainmentChanged_ABroadcastQuotedBackConverges
func (s *CoreDataService) ContainmentChanged() {
	s.feeds.drop(protocol.FeedContainment)
	now := clock.Now()
	e, ok := s.feedCurrent("", protocol.FeedContainment, now)
	if !ok {
		log.Printf("core_feeds: containment changed but the snapshot did not build — nothing broadcast; the next heartbeats retry")
		return
	}
	s.resp.sendData(protocol.SubjectContainmentSnapshot, protocol.StationBroadcast, e.value)
	for _, st := range s.feeds.quotingStations(protocol.FeedContainment) {
		s.feeds.recordPush(st, protocol.FeedContainment, e.digest, now)
	}
}
