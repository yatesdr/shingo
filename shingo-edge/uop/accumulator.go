package uop

import (
	"encoding/json"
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
	// The scope_kind values a seq is allocated under and Core guards order
	// on. They live in protocol so the two sides spell them once: a rename is
	// a migration on both.
	invDeltaScopeBin         = protocol.InvDeltaScopeBin
	invDeltaScopeBucketLevel = protocol.InvDeltaScopeBucketLevel

	// defaultInventoryDeltaInterval is the periodic flush cadence: the
	// protocol's flush window, which Core reads an Edge's clock offset against.
	defaultInventoryDeltaInterval = protocol.InventoryDeltaFlushWindow
)

// binDeltaEntry is one bin's unflushed delta and its window. Every field is
// read and written under mu.
type binDeltaEntry struct {
	mu          lockcheck.Mutex[lockorder.UOPBin]
	binID       int64
	delta       int
	payloadCode string
	reason      protocol.BinUOPDeltaReason
	// epoch is the bin's load-lifecycle epoch, Core's, stamped on each
	// outgoing BinUOPDelta: Core's dedup is per (station, scope_kind,
	// scope_key, epoch), so replay protection is per load, not per bin.
	epoch       int64
	windowStart time.Time
	windowEnd   time.Time

	// lastTouched is the wall-clock time of the last record or flush commit,
	// which evictIdle reads; an evicted entry is made again by the next
	// recordBin.
	lastTouched time.Time

	// evicted is set under mu by evictIdle just before it deletes the entry.
	// recordBin checks it under the same lock and retries against a fresh
	// entry, so a record that raced the eviction is not written into an entry
	// the map no longer holds.
	// PIN: TestAccumulator_EvictDoesNotLoseRacingDelta
	evicted bool

	// netted is the part of delta the scope's durable net ALREADY holds: a
	// flush whose seq UPSERT (which adds to the net) succeeded and whose outbox
	// INSERT then failed. The retry adds only delta - netted, or the net would
	// count that window twice and Core would apply it twice. nettedEpoch is the
	// scope row it went into; a different epoch is a different row, which
	// holds none of it.
	netted      int
	nettedEpoch int64

	// flushed is this entry's windows as enqueued, appended at each flush
	// commit. When a pickup reaches the Edge late, the windows of the lifted
	// generation that started at or after the lift are the ones Core refuses
	// as after_lift; takeAfterLift sums them from here with no statement and
	// clears the list. A window of another generation resets the list. Capped
	// at maxFlushedWindows, dropping the oldest.
	flushed []flushedWindow
}

// flushedWindow is one enqueued window of a bin entry (binDeltaEntry.flushed).
type flushedWindow struct {
	start time.Time
	epoch int64
	delta int
}

// maxFlushedWindows bounds binDeltaEntry.flushed: about 5.7 hours of
// continuous 5-s windows. A pickup later than that after the lift loses the
// oldest windows past it from the move; Core still refuses them.
const maxFlushedWindows = 4096

// flushedWindowsKeep is how long evictIdle keeps an idle entry that still
// holds flushed windows (a carrier whose pickup has not reached the Edge).
const flushedWindowsKeep = 24 * time.Hour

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

	// evicted is binDeltaEntry.evicted for a pile key.
	evicted bool
}

// accumulator holds the bin deltas and dirty pile levels the Edge owes Core
// and flushes them to the outbox each interval and whenever a caller flushes
// (Mutator.Flush and the verbs that flush). A bin sums a signed delta; a pile
// write only marks its key, and the flush reads the level then (flushBuckets),
// so the level is right when a capture races a drain and when two local nodes
// share one core name. A flush snapshots each entry under its lock, does the
// database work without it, and subtracts the snapshot only after the enqueue
// succeeded (send-then-sweep): a failure or a panic leaves the entry whole for
// the next flush, with nothing to restore. Mutator is its only surface.
type accumulator struct {
	db        *store.DB
	stationID string
	interval  time.Duration

	// Two sync.Maps. Keys are stable strings:
	//   bin entry:    strconv(BinID), which is also the bin seq scope key
	//   bucket entry: bucketLevelKey(core_node_name, payload, state), which
	//                 is also the level's seq scope key; "#<node id>" stands
	//                 in for a core name the mark did not carry.
	bins    sync.Map // map[string]*binDeltaEntry
	buckets sync.Map // map[string]*bucketLevelEntry

	// flushMu serializes flush passes against each other (stop's final
	// flush must not race with the periodic loop). recordBin /
	// markBucket do not take this lock.
	flushMu lockcheck.Mutex[lockorder.UOPFlush]

	stopOnce sync.Once
	stopCh   chan struct{}

	// flushSignal gets one value, without blocking, after each flush pass.
	// Nothing reads it.
	flushSignal chan struct{}

	// now, when set (by a test), is the window clock; nil reads clock.Now.
	now func() time.Time

	// recordHook, when set (by a test), runs in recordBin after LoadOrStore
	// and before the entry lock: the window in which an eviction can delete
	// the entry (TestAccumulator_EvictDoesNotLoseRacingDelta).
	recordHook func()

	debugLog DebugLogFunc

	// bootedAt is when this accumulator was built: a lift before it may have
	// windows flushed by a previous process, which the in-memory lists do not
	// hold (takeAfterLift reads the outbox then).
	bootedAt time.Time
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
		bootedAt:    clock.Now().UTC(),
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

// recordBin adds a signed delta to the bin's window; a zero delta or a bin id
// <= 0 records nothing. payloadCode is what Core validates against the bin row.
// The deltas of one window sum into one envelope at the next flush, under the
// reason last recorded, except that a capture_reduction holds for the rest of
// its window: Core clears the manifest when a capture takes the bin to 0
// (shingo-core uop/applier.go), and a PULL PARTS LINESIDE release sends no
// count, so the capture's delta is the only writer of that clear. epoch is the
// bin's load-lifecycle epoch: the window's first record sets it and a later,
// higher one rolls it forward; 0 when unknown, which Core applies with no
// stale-generation check.
// PIN: TestPin_CaptureThenTickInOneWindowKeepsTheCapture
func (r *accumulator) recordBin(binID int64, payloadCode string, delta int, reason protocol.BinUOPDeltaReason, epoch int64) {
	if delta == 0 {
		return
	}
	if binID <= 0 {
		return
	}
	key := strconv.FormatInt(binID, 10)
	now := r.clock()

	for {
		v, _ := r.bins.LoadOrStore(key, &binDeltaEntry{
			binID:       binID,
			payloadCode: payloadCode,
			epoch:       epoch,
			windowStart: now,
		})
		e := v.(*binDeltaEntry)

		if r.recordHook != nil {
			r.recordHook()
		}

		e.mu.Lock()
		if e.evicted {
			// The entry raced evictIdle and is leaving the map; a delta
			// written into it would be lost. Drop the stale pointer and
			// retry, so LoadOrStore stores a fresh entry.
			e.mu.Unlock()
			r.bins.CompareAndDelete(key, e)
			continue
		}
		if e.delta == 0 {
			// First contribution to this window — anchor the start.
			e.windowStart = now
			e.payloadCode = payloadCode
			e.epoch = epoch
		} else if epoch > e.epoch {
			// A mid-window generation change: the older epoch's residual
			// flushes under the newer one, so ticks of the carrier's previous
			// life are charged to this one. Nothing yet says which generation
			// a tick after the change belongs to.
			e.epoch = epoch
		}
		e.delta += delta
		if e.reason != protocol.ReasonCaptureReduction || e.delta == delta {
			// A capture holds its window (see the doc above); a fresh
			// window takes whatever reason opens it.
			e.reason = reason
		}
		e.windowEnd = now
		e.lastTouched = now
		e.mu.Unlock()
		break
	}

	r.debugLog.Log("inventory_delta: bin=%d delta=%+d reason=%s payload=%q epoch=%d",
		binID, delta, reason, payloadCode, epoch)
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

// flush runs one synchronous flush pass: the bins, the pile levels, then the
// eviction of idle entries. The periodic loop calls it, and so does each
// boundary that ships what was counted before it: an order release, a
// loader's load, the A/B active-pull flip, a bin pickup, a pile write outside
// the capture and the tick. Safe from any goroutine; serialised by flushMu.
func (r *accumulator) flush() {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	r.flushBins()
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

// flushBins ships each bin entry's delta send-then-sweep (see accumulator):
// a failure or a panic leaves the entry, and the next flush sends the same
// delta plus what was recorded meanwhile as one window. A panic is recovered
// per entry, logged, and the range goes on.
func (r *accumulator) flushBins() {
	r.bins.Range(func(key, value any) bool {
		k := key.(string)
		e := value.(*binDeltaEntry)

		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("PANIC uop-accumulator-loop flushBins-callback bin=%s: %v\n%s",
					k, rec, debug.Stack())
				// Nothing to restore: e changes only at the commit.
			}
		}()

		// SNAPSHOT under e.mu. Do not mutate e.
		e.mu.Lock()
		if e.delta == 0 {
			e.mu.Unlock()
			return true
		}
		sBinID := e.binID
		sDelta := e.delta
		sPayloadCode := e.payloadCode
		sReason := e.reason
		sEpoch := e.epoch
		sWindowStart := e.windowStart
		sWindowEnd := e.windowEnd
		netAdd := sDelta
		if e.netted != 0 && e.nettedEpoch == sEpoch {
			netAdd = sDelta - e.netted
		}
		e.mu.Unlock()

		// SEND with no lock held; a record meanwhile joins the next window.
		// The seq is per (scope_kind, scope_key, epoch), so a new life of the
		// bin starts at 1; the same statement adds the window to the net.
		seq, net, err := r.db.AllocateInventoryDeltaSeq(invDeltaScopeBin, k, sEpoch, int64(netAdd))
		if err != nil {
			log.Printf("uop accumulator: allocate bin seq key=%s epoch=%d: %v", k, sEpoch, err)
			return true
		}
		// From here to the enqueue, the net holds this window. Any failure
		// below leaves the entry's delta for the next flush, which must not
		// add it to the net again.
		markNetted := func() {
			e.mu.Lock()
			e.netted, e.nettedEpoch = sDelta, sEpoch
			e.mu.Unlock()
		}
		env, encErr := protocol.NewDataEnvelope(
			protocol.SubjectBinUOPDelta,
			protocol.Address{Role: protocol.RoleEdge, Station: r.stationID},
			protocol.Address{Role: protocol.RoleCore},
			&protocol.BinUOPDelta{
				BinID:       sBinID,
				PayloadCode: sPayloadCode,
				Delta:       sDelta,
				Reason:      sReason,
				SequenceID:  seq,
				Epoch:       sEpoch,
				WindowStart: sWindowStart,
				WindowEnd:   sWindowEnd,
				Net:         &net,
			},
		)
		if encErr != nil {
			markNetted()
			log.Printf("uop accumulator: build bin envelope key=%s: %v", k, encErr)
			return true
		}
		data, encErr := env.Encode()
		if encErr != nil {
			markNetted()
			log.Printf("uop accumulator: encode bin envelope key=%s: %v", k, encErr)
			return true
		}
		if _, err := r.db.EnqueueOutbox(data, protocol.SubjectBinUOPDelta); err != nil {
			markNetted()
			log.Printf("ERROR: uop accumulator: enqueue bin envelope key=%s: %v (entry intact, next flush retries)", k, err)
			return true
		}

		// COMMIT: subtract the snapshot; what was recorded during the send
		// stays for the next flush. The net holds exactly what is enqueued.
		e.mu.Lock()
		e.delta -= sDelta
		e.netted = 0
		e.lastTouched = time.Now().UTC()
		// Remember the window for a late pickup (takeAfterLift).
		if n := len(e.flushed); n > 0 && e.flushed[n-1].epoch != sEpoch {
			e.flushed = e.flushed[:0]
		}
		if len(e.flushed) >= maxFlushedWindows {
			e.flushed = append(e.flushed[:0], e.flushed[1:]...)
		}
		e.flushed = append(e.flushed, flushedWindow{start: sWindowStart, epoch: sEpoch, delta: sDelta})
		if e.delta == 0 {
			// No concurrent records during send — full reset.
			e.reason = ""
			e.windowStart = time.Time{}
			e.windowEnd = time.Time{}
		} else {
			// Records arrived during the send, at or after sWindowEnd: the
			// next window starts there. windowEnd, reason and payloadCode
			// stay as those records set them.
			e.windowStart = sWindowEnd
		}
		e.mu.Unlock()

		r.debugLog.Log("uop accumulator: flushed bin=%d delta=%+d seq=%d epoch=%d reason=%s",
			sBinID, sDelta, seq, sEpoch, sReason)
		return true
	})
}

// flushBuckets sends one LinesideBucketLevel per dirty pile key. Same
// send-then-sweep shape as flushBins (nothing is cleared until the enqueue
// succeeds), with one difference: the qty is not carried by the entry but READ
// here, as the sum over every process node with the key's core name
// (lineside.Level). One read per dirty key per flush; a clean key costs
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

// evictIdle deletes the entries with nothing to send (a zero delta; a clean
// pile key) last touched more than maxIdle ago, so the maps do not keep every
// key ever recorded; the next record makes the entry again. Kept: a bin entry
// with a non-zero netted (the next window must still subtract what the net
// holds) and, for flushedWindowsKeep, one holding flushed windows. Each entry
// is marked evicted under its lock before the delete (binDeltaEntry.evicted).
// flush calls it after its two passes.
func (r *accumulator) evictIdle(maxIdle time.Duration) {
	cutoff := time.Now().UTC().Add(-maxIdle)
	r.bins.Range(func(key, value any) bool {
		e := value.(*binDeltaEntry)
		e.mu.Lock()
		// Flushed windows are a carrier whose pickup has not been heard: kept
		// a day, so a late pickup still finds the windows after its lift.
		entryCutoff := cutoff
		if len(e.flushed) > 0 {
			entryCutoff = time.Now().UTC().Add(-flushedWindowsKeep)
		}
		idle := e.delta == 0 && e.netted == 0 && !e.lastTouched.IsZero() && e.lastTouched.Before(entryCutoff)
		if idle {
			// Marked before the unlock, so the next recordBin retries;
			// CompareAndDelete removes only this pointer, never a fresh
			// entry a retry stored under the key.
			e.evicted = true
		}
		e.mu.Unlock()
		if idle {
			r.bins.CompareAndDelete(key, e)
		}
		return true
	})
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

// clock is the window clock: protocol/clock's, not wall time. A window's start
// is one of the two times the late-lift rule compares, the other being Core's
// lifted_at off clock.Now, so under a sim clock both must read the same clock.
func (r *accumulator) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return clock.Now().UTC()
}

// takeAfterLift takes out of the books, for bin binID, the windows of
// generation epoch that started at or after liftedAt: the ticks counted after
// the robot lifted the carrier, which Core refuses as after_lift. It returns
// their signed sum (negative for consumption) and clears the entry's flushed
// list, since the carrier has left.
//
//   - The unflushed part: taken out of the entry if its window started at or
//     after liftedAt (it is never sent); a window straddling the lift stays
//     and flushes to the carrier, as Core will apply it.
//   - The flushed windows: summed from the entry's in-memory list (+0). After
//     an Edge restart the list is empty, so when the lift is older than this
//     accumulator the outbox's own rows are read instead (one read, only for
//     a pickup late across a restart).
//
// Under flushMu, so no flush moves a window between the two halves.
func (r *accumulator) takeAfterLift(binID, epoch int64, liftedAt time.Time) (int, error) {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	sum := 0
	var flushed []flushedWindow
	if v, ok := r.bins.Load(strconv.FormatInt(binID, 10)); ok {
		e := v.(*binDeltaEntry)
		e.mu.Lock()
		if e.delta != 0 && e.epoch == epoch && !e.windowStart.Before(liftedAt) {
			sum += e.delta
			e.delta, e.netted = 0, 0
			e.reason = ""
			e.windowStart, e.windowEnd = time.Time{}, time.Time{}
		}
		flushed = e.flushed
		e.flushed = nil
		e.mu.Unlock()
	}
	if liftedAt.Before(r.bootedAt) {
		n, err := r.flushedSinceFromOutbox(binID, epoch, liftedAt)
		if err != nil {
			return sum, err
		}
		return sum + n, nil
	}
	for _, w := range flushed {
		if w.epoch == epoch && !w.start.Before(liftedAt) {
			sum += w.delta
		}
	}
	return sum, nil
}

// flushedSinceFromOutbox sums the bin_uop_delta rows of (binID, epoch) in the
// outbox whose window started at or after since: takeAfterLift's fallback
// after a restart. One read.
func (r *accumulator) flushedSinceFromOutbox(binID, epoch int64, since time.Time) (int, error) {
	payloads, err := r.db.OutboxPayloadsSince(protocol.SubjectBinUOPDelta, since.Add(-time.Second))
	if err != nil {
		return 0, fmt.Errorf("read outbox for windows after the lift of bin %d: %w", binID, err)
	}
	sum := 0
	for _, raw := range payloads {
		var env protocol.Envelope
		if json.Unmarshal(raw, &env) != nil {
			continue
		}
		var data protocol.Data
		if env.DecodePayload(&data) != nil {
			continue
		}
		var d protocol.BinUOPDelta
		if json.Unmarshal(data.Body, &d) != nil {
			continue
		}
		if d.BinID == binID && d.Epoch == epoch && !d.WindowStart.Before(since) {
			sum += d.Delta
		}
	}
	return sum, nil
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
