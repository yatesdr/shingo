// node_generation.go — the counter that tells a station view its cell picture
// may have moved, without reading process_nodes. The view's version is derived
// from what the build already holds (domain.CellPictureVersion); process_nodes
// is the one input it does not hold, so its writers publish a generation
// instead. Seeded from the boot clock, so no run repeats another's values.
// Process-wide, not per process: a node write on one process makes every
// board fetch its picture once more, which is cheaper to keep right than a
// per-process map through deletes and moves between processes, and
// over-invalidating is the safe direction.

package processes

import (
	"sync/atomic"
	"time"
)

var nodeGeneration atomic.Uint64

func init() {
	nodeGeneration.Store(uint64(time.Now().UnixNano()))
}

// NodeGeneration is the current value. It changes on every write to
// process_nodes and never repeats within a run.
func NodeGeneration() uint64 { return nodeGeneration.Load() }

// BumpNodeGeneration records that process_nodes was written. Every writer
// calls it after its write lands (after the commit, in a transaction): this
// package's, service StationService's and ChangeoverService's own SQL, and the
// root store's wrappers of the store/counters and store/stations writes. A
// writer that misses it leaves boards drawing the cell as it was.
// PIN: TestProcessNodeWritersPublishTheirGeneration
func BumpNodeGeneration() { nodeGeneration.Add(1) }
