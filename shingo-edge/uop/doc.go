// Package uop holds the Edge's slot-lifecycle verbs (the writes of a seat's
// active-bin pointer, cached count and stamp) and the bin deltas and pile levels
// the Edge owes Core. Mutator is the surface (Sink, which the engine holds as
// InventoryDeltaSink); the accumulator behind it is unexported.
//
// The Edge owns the count of a bin at one of its nodes and is the only writer
// of a pile; Core mirrors both, and nothing heals the Edge from Core. A bin
// delta carries its scope's running net, so the next message heals a lost,
// repeated or reordered one; a pile goes as its level, and the boot re-sends
// every level. The design: docs/uop-architecture.md.
package uop
