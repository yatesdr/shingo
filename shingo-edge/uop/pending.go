package uop

import (
	"shingo/protocol"
)

// Pending is the pile levels the accumulator has sent, at one instant, for the
// lineside report. The report states a pile as the last level enqueued, so a
// write the flush has not sent never reads as a divergence. WithPending runs
// its caller under flushMu, which every flush holds from its seq allocation to
// its commit: no flush lands between the caller's reads, the snapshot and its
// own enqueue.
type Pending struct {
	buckets map[pendingBucketKey]int
}

type pendingBucketKey struct {
	coreNodeName string
	payload      string
}

// Bucket is the active pile level Core holds for (core node, payload) as of the
// outbox: the last level enqueued, or 0 for a key the accumulator is tracking
// but has not sent since boot (Core has nothing from this Edge for it yet). ok
// is false when the accumulator has no entry for the key, and the caller's own
// read of the table is then the level (nothing has changed it unsent; the boot
// resend marks every row).
func (p Pending) Bucket(coreNodeName, payload string) (qty int, ok bool) {
	qty, ok = p.buckets[pendingBucketKey{coreNodeName: coreNodeName, payload: payload}]
	return qty, ok
}

// WithPending snapshots the sent pile levels and runs fn with them, both under
// flushMu, so fn's reads and writes see the same flushes as the snapshot. No
// statement is issued here beyond what fn issues. fn runs with the flush lock
// held: keep it to the report's one SELECT and one enqueue.
func (m *Mutator) WithPending(fn func(Pending) error) error {
	m.acc.flushMu.Lock()
	defer m.acc.flushMu.Unlock()
	return fn(m.acc.pending())
}

// pending snapshots every active pile key's sent level. The caller holds
// flushMu.
func (r *accumulator) pending() Pending {
	p := Pending{buckets: map[pendingBucketKey]int{}}
	r.buckets.Range(func(_, value any) bool {
		e := value.(*bucketLevelEntry)
		e.mu.Lock()
		active, core := e.state == protocol.LinesideBucketActive, e.coreNodeName
		k := pendingBucketKey{coreNodeName: core, payload: e.payloadCode}
		qty := e.sentQty // 0 while never sent
		e.mu.Unlock()
		if active && core != "" {
			p.buckets[k] = qty
		}
		return true
	})
	return p
}
