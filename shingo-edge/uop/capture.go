package uop

import (
	"database/sql"
	"fmt"
	"log"

	"shingo/protocol"
)

// CaptureEvent carries a release click's capture, from the order, the
// disposition and the node as the engine resolved them at the release.
type CaptureEvent struct {
	NodeID int64

	// CoreNodeName is the name Core keys the pile level by, from the process
	// node row the capture drives.
	CoreNodeName string

	// Disposition is the operator's release; only Mode ==
	// DispositionCaptureLineside captures.
	Disposition ReleaseDisposition

	// BinID and PayloadCode are the released bin the parts came off, and the
	// order's recorded payload; BinID 0 is logged loud.
	BinID       int64
	PayloadCode string

	// BinEpoch is the released bin's load-lifecycle epoch, from the seat at
	// the release.
	BinEpoch int64

	// InTx, when set, runs in the same transaction as the pile writes: the
	// caller's record of what it captured (the release ledger), so the gains
	// and their record commit together or not at all. The in-memory level
	// marks and the bin's reduction follow the commit.
	InTx func(tx *sql.Tx) error

	// SuppressBinDelta is true for the supply leg (Order A) of a
	// two-robot swap. The supply bin is fresh and had nothing pulled
	// from it, so the leg captures nothing: no pile (a pile exists only
	// for parts a bin paid for).
	SuppressBinDelta bool
}

// CaptureToLineside performs a release click's capture. A pull is a transfer
// (bin to bench), not consumption: the bin loses what the piles gain.
//
//  1. The supply leg (SuppressBinDelta): nothing; no bin paid for the parts.
//  2. Each (part, qty > 0) of the disposition's LinesideCapture is added to
//     the node's active pile of the part (never a stranded one), and the
//     pile's level marked.
//  3. The bin's reduction is no delta here: it reaches Core as the release's
//     capture row in the station log.
//
// It returns capturedTotal. A failed pile write returns: with InTx nothing was
// written; without, the piles written before it keep their gain and marks.
// No level reaches Core before the release's flush.
func (m *Mutator) CaptureToLineside(ev CaptureEvent) (capturedTotal int, err error) {
	if ev.SuppressBinDelta || ev.Disposition.Mode != DispositionCaptureLineside {
		return 0, nil
	}
	parts := map[string]int{}
	for part, qty := range ev.Disposition.LinesideCapture {
		if qty <= 0 || part == "" {
			continue
		}
		parts[part] = qty
	}
	if ev.InTx != nil {
		if err := m.buckets.CaptureLinesideBuckets(ev.NodeID, parts, ev.InTx); err != nil {
			return 0, err
		}
	} else {
		for part, qty := range parts {
			if _, err := m.buckets.CaptureLinesideBucket(ev.NodeID, part, qty); err != nil {
				return capturedTotal, fmt.Errorf("capture lineside pile (node=%d part=%s): %w",
					ev.NodeID, part, err)
			}
			// A pile written before a later one failed keeps its mark, as
			// the per-part writes always did.
			m.acc.markBucket(ev.NodeID, ev.CoreNodeName, part, protocol.LinesideBucketActive, 0)
			capturedTotal += qty
		}
		parts = nil
	}
	for part, qty := range parts {
		// The CHIP's payload, not the bin's. They are the same on a
		// single-payload node and different the moment an operator pulls
		// one of several allowed payloads off a bin holding another.
		m.acc.markBucket(ev.NodeID, ev.CoreNodeName, part, protocol.LinesideBucketActive, 0)
		capturedTotal += qty
	}

	if capturedTotal > 0 && ev.BinID == 0 {
		// Logged loud: with no bin the release clears the manifest with
		// RemainingUOP &0 (ComputeReleaseRemainingUOP), and a capture with
		// no bin should show in the log.
		log.Printf("ERROR: uop capture: captured with no bin (BinID=0) node=%d payload=%q captured_total=%d disposition=%q",
			ev.NodeID, ev.PayloadCode, capturedTotal, ev.Disposition.Mode)
	}
	return capturedTotal, nil
}
