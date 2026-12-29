// Package uop holds the Edge's slot-lifecycle verbs (the writes of a seat's
// active-bin pointer, cached count and stamp) and the pile levels the Edge owes
// Core. Mutator is the surface (Sink, which the engine holds as
// InventoryDeltaSink); the accumulator behind it is unexported.
//
// The Edge is the only writer of a pile; Core mirrors it. A pile goes as its
// level, so the next message heals a lost, repeated or reordered one, and the
// boot re-sends every level. A bin's strokes reach Core as the station log's
// draw rows, not from here. The design: docs/uop-architecture.md.
package uop
