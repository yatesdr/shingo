package stationlog

import "sync/atomic"

// ring.go: the log's doorbell. Each row Append, AppendDraw or AppendSeat writes
// rings every bell registered (OnAppend), so the shipper (shingoedge/logship)
// hears every row however it was written: a counted poll, a cart word, a
// RELEASE, a count, a start. A row written inside a transaction rings before
// its commit; the store holds one connection (store.Open), so a shipper's read
// on it waits for that commit and reads the row, and reads nothing of a
// transaction rolled back.

// bells is every registered doorbell. Copied on write: an append reads it
// with no lock.
var bells atomic.Pointer[[]*func()]

// OnAppend registers fn to run after each row is appended, on the goroutine
// that appended it; fn should not block. It returns the call that takes fn off.
// PIN: TestStationLog_EveryAppendRingsTheBells
func OnAppend(fn func()) (off func()) {
	p := &fn
	for {
		old := bells.Load()
		next := []*func(){p}
		if old != nil {
			next = append(append([]*func(){}, (*old)...), p)
		}
		if bells.CompareAndSwap(old, &next) {
			break
		}
	}
	return func() {
		for {
			old := bells.Load()
			if old == nil {
				return
			}
			next := make([]*func(), 0, len(*old))
			for _, b := range *old {
				if b != p {
					next = append(next, b)
				}
			}
			if bells.CompareAndSwap(old, &next) {
				return
			}
		}
	}
}

// rung rings every registered doorbell: a row was appended.
func rung() {
	if bs := bells.Load(); bs != nil {
		for _, b := range *bs {
			(*b)()
		}
	}
}
