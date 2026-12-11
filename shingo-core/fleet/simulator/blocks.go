package simulator

// CompleteBlock emits EmitBlockCompleted for one block, as rds.Poller does for
// a block that reaches FINISHED (fleet.TrackerEmitter), and reports whether it
// emitted: false for an unknown order, an unresolvable one, or no InitTracker.
// The binTask goes through verbatim; the engine routes the block by the order's
// record of what it sent, found by blockID (engine/wiring_block_completed.go).
// The driver calls it for each block whose transit has elapsed, the last block
// of a complete order just ahead of its FINISHED. startTime and terminateTime
// are epoch seconds on the sim clock, as SEER stamps a FINISHED block
// (rds.BlockDetail); 0/0 means the vendor did not report them. Resolve and emit
// run outside s.mu, as DriveState's do.
func (s *SimulatorBackend) CompleteBlock(vendorOrderID, blockID, location, binTask string, startTime, terminateTime int64) bool {
	s.mu.RLock()
	emitter := s.emitter
	resolver := s.resolver
	_, exists := s.orders[vendorOrderID]
	s.mu.RUnlock()

	if !exists || emitter == nil || resolver == nil {
		return false
	}
	orderID, err := resolver.ResolveVendorOrderID(vendorOrderID)
	if err != nil {
		return false
	}
	emitter.EmitBlockCompleted(orderID, vendorOrderID, blockID, location, binTask, startTime, terminateTime)
	return true
}
