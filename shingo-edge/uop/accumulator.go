package uop

import (
	"fmt"
	"log"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingoedge/internal/lockorder"
	"shingoedge/store"
)

const (
	// The scope_kind a pile level's seq is allocated under and Core guards
	// order on. It lives in protocol so the two sides spell it once: a rename
	// is a migration on both.
	invDeltaScopeBucketLevel = protocol.InvDeltaScopeBucketLevel

	// defaultInventoryDeltaInterval is the periodic flush cadence: the
	// protocol's flush window, which Core reads an Edge's clock offset against.
	defaultInventoryDeltaInterval = protocol.InventoryDeltaFlushWindow
)

// bucketLevelEntry is one pile level the Edge owes Core: a dirty flag and the
// drains of the flush window, keyed by (core node, payload, state). It holds
// no qty of its own; the flush reads the level (see flushBuckets).
type bucketLevelEntry struct {
	mu lockcheck.Mutex[lockorder.UOPBucket]
	// nodeID is a local process node carrying the key, kept so a flush can
	// resolve a core_node_name the mark did not carry.
	nodeID       int64
	coreNodeName string
	payloadCode  string
	state        protocol.LinesideBucketState

	// marks counts every write to the key; sentMarks is marks as of the
	// last level enqueued. The key is dirty while they differ, so a write
	// that lands while a flush is sending stays dirty for the next one.
	marks     uint64
	sentMarks uint64
	// drained is the consume drains recorded since the last level enqueued,
	// for Core's drain ledger (LinesideBucketLevel.Drained).
	drained     int
	lastTouched time.Time

	// sent / sentQty are the last level enqueued for the key: what Core
	// holds once it has applied everything ahead of it in the outbox. The
	// lineside report states the bucket as that (Pending.Bucket).
	sent    bool
	sentQty int

	// evicted is set under mu by evictIdle just before it deletes the entry.
	// markBucket checks it under the same lock and retries against a fresh
	// entry, so a mark that raced the eviction is not written into an entry
	// the map no longer holds.
	evicted bool
}

// accumulator holds the dirty pile levels the Edge owes Core and flushes them
// to the outbox each interval and whenever a caller flushes (Mutator.Flush and
// the verbs that flush). A pile write only marks its key, and the flush reads
// the level then (flushBuckets), so the level is right when a capture races a
// drain and when two local nodes share one core name. A flush snapshots each
// entry under its lock, does the database work without it, and clears the
// snapshot only after the enqueue succeeded (send-then-sweep): a failure or a
// panic leaves the entry whole for the next flush, with nothing to restore.
// Mutator is its only surface.
type accumulator struct {
	db        *store.DB
	stationID string
	interval  time.Duration

	// buckets is keyed by bucketLevelKey(core_node_name, payload, state),
	// which is also the level's seq scope key; "#<node id>" stands in for a
	// core name the mark did not carry.
	buckets sync.Map // map[string]*bucketLevelEntry

	// flushMu serializes flush passes against each other (stop's final
	// flush must not race with the periodic loop). markBucket does not take
	// this lock.
	flushMu lockcheck.Mutex[lockorder.UOPFlush]

	stopOnce sync.Once
	stopCh   chan struct{}

	// flushSignal gets one value, without blocking, after each flush pass.
	// Nothing reads it.
	flushSignal chan struct{}

	// now, when set (by a test), is the window clock; nil reads clock.Now.
	now func() time.Time

	debugLog DebugLogFunc
}

// newAccumulator constructs an accumulator for the given Edge identity.
// Caller wires debugLog and interval via the Mutator wrapper before
// calling start.
func newAccumulator(db *store.DB, stationID string) *accumulator {
	return &accumulator{
		db:          db,
		stationID:   stationID,
		interval:    defaultInventoryDeltaInterval,
		stopCh:      make(chan struct{}),
		flushSignal: make(chan struct{}, 1),
	}
}

// setInterval overrides the periodic flush cadence; d <= 0 is ignored. The
// running loop does not pick up a change, so it is called before start.
func (r *accumulator) setInterval(d time.Duration) {
	if d > 0 {
		r.interval = d
	}
}

// start begins the periodic flush loop. A start after stop runs a loop that
// returns at once (stopCh is closed); two starts run two loops.
func (r *accumulator) start() {
	go r.loop()
}

// stop halts the periodic loop and runs one final flush, so what was
// accumulated at shutdown still reaches the outbox. A second stop does nothing.
func (r *accumulator) stop() {
	r.stopOnce.Do(func() {
		close(r.stopCh)
		r.flush()
	})
}

// markBucket records that a write changed the pile row(s) under (core node,
// payload, state), so the next flush sends that key's level. drained is the
// consume drain the write took (0 for anything but a drain), summed into the
// window for Core's drain ledger. Every writer of node_lineside_bucket calls
// this after its write, including a delete (the level it sends is then 0).
//
// coreNodeName may be empty when the caller could not resolve it; the flush
// resolves it from nodeID. The mark never reads the database.
func (r *accumulator) markBucket(nodeID int64, coreNodeName, payloadCode string, state protocol.LinesideBucketState, drained int) {
	if payloadCode == "" || (coreNodeName == "" && nodeID <= 0) {
		return
	}
	key := bucketLevelKey(coreNodeName, nodeID, payloadCode, state)
	now := r.clock()

	for {
		v, _ := r.buckets.LoadOrStore(key, &bucketLevelEntry{
			nodeID:       nodeID,
			coreNodeName: coreNodeName,
			payloadCode:  payloadCode,
			state:        state,
		})
		e := v.(*bucketLevelEntry)

		e.mu.Lock()
		if e.evicted {
			// Raced evictIdle: retry against a fresh entry.
			e.mu.Unlock()
			r.buckets.CompareAndDelete(key, e)
			continue
		}
		e.marks++
		e.drained += drained
		e.lastTouched = now
		e.mu.Unlock()
		break
	}

	r.debugLog.Log("inventory_delta: pile dirty node=%d core=%q payload=%q state=%s drained=%d",
		nodeID, coreNodeName, payloadCode, state, drained)
}

// flush runs one synchronous flush pass: the pile levels, then the eviction
// of idle entries. The periodic loop calls it, and so does each
// boundary that ships what was counted before it: an order release, a
// loader's load, the A/B active-pull flip, a bin pickup, a pile write outside
// the capture and the tick. Safe from any goroutine; serialised by flushMu.
func (r *accumulator) flush() {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	r.flushBuckets()
	// At the flush cadence, not the record cadence: one more Range.
	r.evictIdle(time.Hour)

	select {
	case r.flushSignal <- struct{}{}:
	default:
	}
}

func (r *accumulator) loop() {
	ticker := clock.Default().NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C():
			r.flush()
		}
	}
}

// flushBuckets sends one LinesideBucketLevel per dirty pile key,
// send-then-sweep (nothing is cleared until the enqueue succeeds). The qty is
// not carried by the entry but READ here, as the sum over every process node
// with the key's core name (lineside.Level). One read per dirty key per flush; a clean key costs
// nothing.
func (r *accumulator) flushBuckets() {
	windowEnd := r.clock()
	r.buckets.Range(func(key, value any) bool {
		k := key.(string)
		e := value.(*bucketLevelEntry)

		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("PANIC uop-accumulator-loop flushBuckets-callback bucket=%s: %v\n%s",
					k, rec, debug.Stack())
			}
		}()

		// SNAPSHOT.
		e.mu.Lock()
		if e.marks == e.sentMarks {
			e.mu.Unlock()
			return true
		}
		sMarks, sDrained := e.marks, e.drained
		sNodeID, sCoreNodeName := e.nodeID, e.coreNodeName
		sPayloadCode, sState := e.payloadCode, e.state
		e.mu.Unlock()

		if sCoreNodeName == "" {
			if node, lookupErr := r.db.GetProcessNode(sNodeID); lookupErr == nil && node != nil {
				sCoreNodeName = node.CoreNodeName
			}
		}
		if sCoreNodeName == "" {
			// Core keys a pile by core_node_name and would refuse a level
			// without one. The row it names cannot become resolvable later
			// (the process node is gone or unnamed), so the mark is dropped
			// loudly instead of retried every flush.
			log.Printf("ERROR: uop accumulator: drop pile level key=%s — no core_node_name resolvable for nodeID=%d (process_node row missing?)",
				k, sNodeID)
			e.mu.Lock()
			e.sentMarks = sMarks
			e.drained -= sDrained
			e.mu.Unlock()
			return true
		}

		// SEND. The level is read after the snapshot, so it includes at
		// least every write the snapshot's marks counted.
		level, err := r.db.LinesidePileLevel(sCoreNodeName, sPayloadCode, string(sState))
		if err != nil {
			log.Printf("uop accumulator: read pile level key=%s: %v", k, err)
			return true
		}
		scope := bucketLevelKey(sCoreNodeName, sNodeID, sPayloadCode, sState)
		seq, err := r.db.AllocateInventoryLevelSeq(invDeltaScopeBucketLevel, scope)
		if err != nil {
			log.Printf("uop accumulator: allocate pile level seq key=%s: %v", scope, err)
			return true
		}
		if err := r.enqueueBucketLevel(&protocol.LinesideBucketLevel{
			CoreNodeName: sCoreNodeName,
			PayloadCode:  sPayloadCode,
			State:        sState,
			Qty:          level,
			Drained:      sDrained,
			SequenceID:   seq,
			WindowEnd:    windowEnd,
		}); err != nil {
			log.Printf("ERROR: uop accumulator: enqueue pile level key=%s: %v (entry intact, next flush retries)", scope, err)
			return true
		}

		// COMMIT. A mark that arrived during the send leaves marks ahead of
		// sentMarks, so the key goes out again next flush.
		e.mu.Lock()
		e.sentMarks = sMarks
		e.drained -= sDrained
		e.sent, e.sentQty = true, level
		e.lastTouched = time.Now().UTC()
		e.mu.Unlock()

		r.debugLog.Log("uop accumulator: flushed pile level core=%q payload=%q state=%s qty=%d drained=%d seq=%d",
			sCoreNodeName, sPayloadCode, sState, level, sDrained, seq)
		return true
	})
}

// enqueueBucketLevel encodes one level and puts it on the outbox.
func (r *accumulator) enqueueBucketLevel(lvl *protocol.LinesideBucketLevel) error {
	env, err := protocol.NewDataEnvelope(
		protocol.SubjectLinesideBucketLevel,
		protocol.Address{Role: protocol.RoleEdge, Station: r.stationID},
		protocol.Address{Role: protocol.RoleCore},
		lvl,
	)
	if err != nil {
		return fmt.Errorf("build envelope: %w", err)
	}
	data, err := env.Encode()
	if err != nil {
		return fmt.Errorf("encode envelope: %w", err)
	}
	_, err = r.db.EnqueueOutbox(data, protocol.SubjectLinesideBucketLevel)
	return err
}

// evictIdle deletes the clean pile keys last touched more than maxIdle ago,
// so the map does not keep every key ever marked; the next mark makes the
// entry again. Each entry is marked evicted under its lock before the delete
// (bucketLevelEntry.evicted). flush calls it after its pass.
func (r *accumulator) evictIdle(maxIdle time.Duration) {
	cutoff := time.Now().UTC().Add(-maxIdle)
	r.buckets.Range(func(key, value any) bool {
		e := value.(*bucketLevelEntry)
		e.mu.Lock()
		idle := e.marks == e.sentMarks && e.drained == 0 && !e.lastTouched.IsZero() && e.lastTouched.Before(cutoff)
		if idle {
			e.evicted = true
		}
		e.mu.Unlock()
		if idle {
			r.buckets.CompareAndDelete(key, e)
		}
		return true
	})
}

// clock is the window clock: protocol/clock's, not wall time, so a pile
// level's window end reads the sim clock under a sim.
func (r *accumulator) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return clock.Now().UTC()
}

// bucketLevelKey is a pile level's key: "<core_node_name>|<payload>|<state>",
// which is also its seq scope_key (InvDeltaScopeBucketLevel), byte-identical
// to the key Core guards the level's order on. A mark with no core name keys
// under "#<local node id>" in its place; the flush resolves the name and sends
// under the real key. A change to the format is a migration on both sides.
func bucketLevelKey(coreNodeName string, nodeID int64, payloadCode string, state protocol.LinesideBucketState) string {
	var sb strings.Builder
	if coreNodeName != "" {
		sb.WriteString(coreNodeName)
	} else {
		sb.WriteByte('#')
		sb.WriteString(strconv.FormatInt(nodeID, 10))
	}
	sb.WriteByte('|')
	sb.WriteString(payloadCode)
	sb.WriteByte('|')
	sb.WriteString(string(state))
	return sb.String()
}
