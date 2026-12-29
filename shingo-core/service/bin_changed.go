package service

// bin_changed.go: the hook a bin write calls after it commits, so the Edges
// watching the bin are pushed its new row instead of waiting for their next
// heartbeat: the LOAD and the replace (LoadAtLine, ReplaceAtLine), produce
// finalize (RecordProducedBin), the release (syncOrClearForReleased) and the
// count (BinService.RecordCount); the engine's CLEAR and home clear call its
// own copy. None of them emits a bin event on the bus.

// SetBinChangedFunc installs the hook. Set once: the engine's through
// Engine.SetBinChangedFunc, and the messaging layer's own, which its count
// applier writes through, by messaging.NewCoreDataService. Atomic because the
// composition root sets it after the engine is built, while HTTP handlers may
// already be writing. Unset: nothing is pushed and the heartbeat carries the
// change.
func (s *BinManifestService) SetBinChangedFunc(fn func(binID int64)) {
	s.binChanged.Store(&fn)
}

func (s *BinManifestService) notifyBinChanged(binID int64) {
	if fn := s.binChanged.Load(); fn != nil && *fn != nil {
		(*fn)(binID)
	}
}

// NotifyBinChanged is the hook for a writer outside this service that bumped a
// bin's generation inside its own transaction (a log page's apply that cleared
// a cart): called after that transaction commits.
func (s *BinManifestService) NotifyBinChanged(binID int64) { s.notifyBinChanged(binID) }
