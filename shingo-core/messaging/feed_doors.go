package messaging

import (
	"sort"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
)

// The change doors' one body: what Core does after a known write to what the
// node list, the scene or the catalog is built from (service.FeedDoors has the
// two doors and their callers). At once it drops the memos, so the next
// heartbeat compares against a build made after the write (one begun before
// it is not stored, feedState.store). A moment later it pushes each station
// Core holds a send record for, once per burst (feedPushDelay): the feeds the
// write changed that the station names, where they differ from what it is last
// known to hold (lastKnown), recorded as pushes. A station with no send record
// gets the change on its next heartbeat. One door-feed send per station runs
// at a time (startNow).
// PIN: TestFeedsChanged_PushesWhatTheWriteChanged

// feedPushDelay coalesces the door calls one station sees in a burst (a node
// save writes the node, its stations and its kanban) into one rebuild and at
// most one send per feed. The bins push's delay.
const feedPushDelay = binsPushDelay

// doorFeedsPlantWide are the feeds the plant-wide door forgets and pushes:
// every feed built from what the doors' writers write. Containment, refusals,
// bins and sourcing have pushes of their own.
var doorFeedsPlantWide = []string{protocol.FeedNodes, protocol.FeedScene, protocol.FeedCatalog}

// doorFeedsAtStations are the per-station door's: the node list, which is
// what a station-scoped write changes.
var doorFeedsAtStations = []string{protocol.FeedNodes}

// doorFeedsOfNodeList are the feeds the node-list message carries: the nodes
// and the scene (sendNodeFeed).
var doorFeedsOfNodeList = []string{protocol.FeedNodes, protocol.FeedScene}

// feedPush is one station's armed push: the feeds the doors named since it was
// armed, and its timer (stopped by a flush that runs it now, FlushPushes).
type feedPush struct {
	keys  map[string]bool
	timer *time.Timer
}

// FeedsChanged is the change doors' body (service.FeedDoors, wired at the
// composition root through Engine.SetFeedsChangedFunc). It is called after a
// write commits: with no stations for a write that may change what any
// station is sent, with the stations whose node lists it changed otherwise.
// It forgets the builds the write made stale at once, then arms a push for
// each of those stations Core holds a send record for.
// PIN: TestFeedsChanged_PushesWhatTheWriteChanged
func (s *CoreDataService) FeedsChanged(stations []string) {
	keys := doorFeedsPlantWide
	if len(stations) == 0 {
		for _, key := range keys {
			s.feeds.drop(key)
		}
		stations = s.feeds.recordedStations(nil)
	} else {
		keys = doorFeedsAtStations
		for _, st := range stations {
			for _, key := range keys {
				s.feeds.dropStation(st, key)
			}
		}
		stations = s.feeds.recordedStations(stations)
	}
	s.feeds.armPushes(stations, keys, s.pushFeeds)
}

// pushFeeds builds those of one station's door feeds it names and sends each
// whose digest differs from the one the station is last known to hold
// (lastKnown: the last send, or a newer quote), once per carrier (sendFeeds).
// It records each send as a push. A failed build sends nothing; the heartbeat
// retries. One runs per station at a time (startNow).
func (s *CoreDataService) pushFeeds(station string, keys []string) {
	defer s.feeds.pushDone(station, s.pushFeeds)
	now := clock.Now()
	current := s.feedReaderAt(station, now)
	due := map[string]feedMemoEntry{}
	held := map[string]string{}
	for _, key := range keys {
		known, speaks := s.feeds.lastKnown(station, key)
		held[key] = known
		if !speaks {
			continue
		}
		if e, ok := current(key); ok && e.digest != known {
			due[key] = e
		}
	}
	if len(due) == 0 {
		return
	}
	// The node list carries the scene: the revision the station is known to
	// hold decides whether the geometry rides it, as the heartbeat's held
	// revision does there.
	if _, ok := held[protocol.FeedScene]; !ok {
		held[protocol.FeedScene], _ = s.feeds.lastKnown(station, protocol.FeedScene)
	}
	s.sendFeeds(station, due, current, held)
	for key, e := range due {
		s.feeds.recordPush(station, key, e.digest, now)
	}
}

// lastKnown is the digest of one key a station is last known to hold or to
// have on its way: the last one sent to it, by the compare or a push, unless
// a heartbeat has quoted a digest since, which it then holds. A heartbeat that
// quotes a digest in the same instant as a send is the one that send answered,
// so the send wins. "" when neither is known. speaks is whether the station
// has named the key on a heartbeat or been sent it: a push sends only what
// the heartbeat compare would, so a key the Edge never names is not pushed.
func (f *feedState) lastKnown(station, key string) (digest string, speaks bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rk := [2]string{station, key}
	var at time.Time
	rec := f.sent[rk]
	if rec != nil {
		digest, at = rec.Last()
	}
	q, quoted := f.quoted[rk]
	if quoted && q.at.After(at) {
		digest = q.digest
	}
	return digest, quoted || rec != nil
}

// recordedStations is the stations Core holds a send record for, sorted: all
// of them, or those of want.
func (f *feedState) recordedStations(want []string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keep := map[string]bool{}
	for rk := range f.sent {
		keep[rk[0]] = true
	}
	var out []string
	if want == nil {
		for st := range keep {
			out = append(out, st)
		}
	} else {
		for _, st := range want {
			if keep[st] {
				out = append(out, st)
				keep[st] = false
			}
		}
	}
	sort.Strings(out)
	return out
}

// armPushes adds keys to each station's armed push, arming one (pushDelay
// later, on its own goroutine) for a station with none. push runs on the
// timer's goroutine with the keys named since the push was armed. While the
// station's send runs it arms nothing and asks for one after it (again,
// pushDone): ONE DOOR-FEED SEND PER STATION AT A TIME (startNow).
func (f *feedState) armPushes(stations, keys []string, push func(station string, keys []string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, st := range stations {
		f.armLocked(st, keys, push)
	}
}

// armLocked is armPushes for one station. Caller holds f.mu.
func (f *feedState) armLocked(station string, keys []string, push func(station string, keys []string)) {
	if f.pushing[station] {
		f.againLocked(station, keys)
		return
	}
	p := f.pending[station]
	if p == nil {
		p = &feedPush{keys: map[string]bool{}}
		f.pending[station] = p
		p.timer = time.AfterFunc(f.pushDelay, func() { push(station, f.pushStarted(station)) })
	}
	for _, key := range keys {
		p.keys[key] = true
	}
}

// againLocked asks for a push of keys after the station's running send.
// Caller holds f.mu.
func (f *feedState) againLocked(station string, keys []string) {
	if f.again[station] == nil {
		f.again[station] = map[string]bool{}
	}
	for _, key := range keys {
		f.again[station][key] = true
	}
}

// pushStarted takes a station's armed push as it begins, so a door from here
// on asks for another after it, counts it as running, and returns its keys,
// sorted.
func (f *feedState) pushStarted(station string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pending[station]
	delete(f.pending, station)
	f.pushing[station] = true
	f.running++
	var keys []string
	if p != nil {
		keys = sortedKeys(p.keys)
	}
	return keys
}

// startNow starts a send of keys to station on the caller's goroutine (the
// heartbeat's compare, a reply) and reports false when the station's send is
// running or its armed push's timer has fired: keys are then asked for after
// it (pushDone). An armed push it starts in place of has its timer stopped and
// its keys asked for after this send. A caller that got true calls pushDone.
// One door-feed send per station runs at a time, so a station is sent its node
// lists and catalogs in the order Core read them, as the bins feed's are
// (sendBins).
// PIN: TestFeedsPush_AnEdgeIsGivenItsNodeListsInTheOrderTheyWereRead
func (f *feedState) startNow(station string, keys []string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pushing[station] {
		f.againLocked(station, keys)
		return false
	}
	if p := f.pending[station]; p != nil {
		if !p.timer.Stop() {
			f.againLocked(station, keys) // its push is starting: this one goes after it
			return false
		}
		delete(f.pending, station)
		f.againLocked(station, sortedKeys(p.keys))
	}
	f.pushing[station] = true
	f.running++
	return true
}

// pushDone ends a send pushStarted or startNow began, whether or not it sent,
// and arms the push a door, a compare or a reply asked for while it ran. The
// end and the arm are one step, so pushesSettled never reads between them.
func (f *feedState) pushDone(station string, push func(station string, keys []string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pushing, station)
	f.running--
	if keys := f.again[station]; len(keys) > 0 {
		delete(f.again, station)
		f.armLocked(station, sortedKeys(keys), push)
	}
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// takeArmed stops the timer of every armed push whose timer has not fired and
// returns those stations, sorted, for the caller to push now (FlushPushes),
// each through pushStarted as its timer would. A push whose timer has fired is
// left to the timer.
func (f *feedState) takeArmed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for station, p := range f.pending {
		if p.timer.Stop() {
			out = append(out, station)
		}
	}
	sort.Strings(out)
	return out
}

// pushesSettled reports whether no push is armed or running.
func (f *feedState) pushesSettled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pending) == 0 && f.running == 0
}
