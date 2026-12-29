package uop

import (
	"shingoedge/store/lineside"
	"shingoedge/store/processes"
)

// Ticker is the PLC tick path's emission: each verb marks the pile drains
// (TickEvent). *Mutator satisfies
// every sub-interface here; a test fake can satisfy one.
type Ticker interface {
	Consumed(ev TickEvent) error
	Produced(ev TickEvent) error
	Fallthrough(ev TickEvent) error
}

// SlotWriter is the writes on process_node_runtime_states: each verb is one
// store call, named for its plant event at the call site.
type SlotWriter interface {
	BindActiveBin(nodeID, binID int64, deltaEpoch int64) error
	CountFromCore(ex processes.DBTX, nodeID int64, activeClaimID *int64, binID, deltaEpoch int64, uop int, by string) (bool, error)
	BindStagedUnlessDeparted(ex processes.DBTX, nodeID int64, activeClaimID *int64, binID, deltaEpoch int64, uop int, by string) (bool, error)
	LeaveSeat(ex processes.DBTX, nodeID int64, l processes.Leave) (landed, wasBound bool, err error)
	SetClaim(nodeID int64, activeClaimID *int64) error
	SetClaimCountAndEpoch(read processes.Carrier, activeClaimID *int64, uop int, binID, deltaEpoch int64, by string) (bool, error)
	Land(ex processes.DBTX, nodeID int64, l processes.LandingBind) (landed, activePull bool, err error)
	ManualLoad(ex processes.DBTX, read processes.Carrier, activeClaimID *int64, binID *int64, deltaEpoch int64, uop int) (bool, error)
}

// Capturer is a release click's capture: the piles' gain and the bin's
// reduction, together.
type Capturer interface {
	CaptureToLineside(ev CaptureEvent) (int, error)
}

// Piles is the pile writes made outside the capture and the tick, and the boot
// resend: the caller writes the rows, and these send the levels.
type Piles interface {
	// PilesChanged marks each key's level dirty and flushes, so the outbox
	// holds the new levels before the call returns.
	PilesChanged(keys ...lineside.Key)
	// ResendLevels marks every pile row's key dirty and flushes, and returns
	// how many keys.
	ResendLevels() (int, error)
}

// Pickup is a bin's pickup: the flush before the seat lets the carrier go.
type Pickup interface {
	OnBinPickedUp(nodeID *int64) error
}

// Boundary is the flush before an orchestration step changes where ticks
// attribute (the release's A/B active-pull flip, commitFlip).
type Boundary interface {
	MarkAttributionBoundary(nodeID int64) error
}

// Sink composes every sub-interface plus Flush and WithPending: what the engine
// holds, as engine.InventoryDeltaSink (an alias).
type Sink interface {
	// WithPending runs fn with a snapshot of the unflushed counts and sent
	// pile levels under the flush lock (Pending): the lineside report reads
	// and enqueues inside it.
	WithPending(fn func(Pending) error) error

	Ticker
	SlotWriter
	Capturer
	Piles
	Pickup
	Boundary

	// Flush runs one synchronous flush pass (Mutator.Flush).
	Flush()
}
