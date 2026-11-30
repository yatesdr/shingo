package uop

import (
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/store/lineside"
)

// PilesChanged marks each key's level dirty and flushes, for a pile write made
// outside the capture and the tick: the cutover's strand, the admin Clear and
// a node retire (and so a process delete) write the rows in the store and hand
// the keys here. The caller has already written the rows; a deleted row's
// level goes out as 0. Every writer of node_lineside_bucket should mark.
// PIN: TestArch_PileWritersAreKnown
func (m *Mutator) PilesChanged(keys ...lineside.Key) {
	for _, k := range keys {
		m.acc.markBucket(k.NodeID, k.CoreNodeName, k.PayloadCode, protocol.LinesideBucketState(k.State), 0)
	}
	m.acc.flush()
}

// ResendLevels is the boot resend: every pile row's key at a live node is
// marked dirty and flushed, so Core's mirror is re-seeded from the Edge with no
// probe of what Core holds (each level carries a fresh seq, and Core sets its
// row to the level). It returns how many keys it marked.
func (m *Mutator) ResendLevels() (int, error) {
	keys, err := m.buckets.ListLinesidePileKeys()
	if err != nil {
		return 0, fmt.Errorf("list lineside piles: %w", err)
	}
	m.PilesChanged(keys...)
	log.Printf("uop: resent %d lineside pile level(s)", len(keys))
	return len(keys), nil
}
