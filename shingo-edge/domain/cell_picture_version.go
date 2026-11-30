package domain

import (
	"hash/fnv"
	"strconv"
)

// cell_picture_version.go — the token the station poll carries instead of the
// cell picture, which costs two queries and a copy of the NGRP map to build
// and changes only when an engineer edits a cell: the page fetches the
// picture only when the token stops matching the one it holds. The token is
// derived from the facts, not announced on an event, so a missed message
// cannot leave it stale. PIN: TestCellPictureVersion_MovesOnEveryDoor.
// Its inputs, each free on the poll:
//
//   - the running style, and the live claims newStationView already reads
//     for the picker block (liveClaimsByStyle);
//   - the node generation, bumped by every writer of process_nodes, the one
//     input the poll does not read (store/processes.BumpNodeGeneration);
//   - the plant generation, the engine's counter for the scene and NGRP
//     caches a node-list response replaces;
//   - the station id: two boards of one cell draw different position sets.

// CellPictureVersionInput is everything CellPictureVersion reads. Every field
// is in hand on a station poll before this is called; see the file comment.
type CellPictureVersionInput struct {
	StationID     int64
	ProcessID     int64
	ActiveStyleID int64
	// NodeGeneration is store/processes.NodeGeneration() — bumped by every
	// writer of process_nodes.
	NodeGeneration uint64
	// PlantGeneration is the engine's counter for the two caches a node-list
	// response replaces: the scene geometry and the NGRP membership.
	PlantGeneration uint64
	// Claims is every LIVE claim of the process, in any order.
	Claims []NodeClaim
}

// CellPictureVersion is the token. Equal strings mean the picture has not
// moved; different strings mean it may have, and the page fetches. The
// claims are folded by XOR over per-claim hashes, not a running hash: they
// arrive in Go map order, and a sequential hash would differ on every poll
// of an untouched cell (PIN: TestCellPictureVersion_DoesNotDependOnClaimOrder).
// The count travels beside the XOR, which alone cannot see a pair of
// identical claims arriving or leaving together.
func CellPictureVersion(in CellPictureVersionInput) string {
	var claimsXOR uint64
	for i := range in.Claims {
		claimsXOR ^= claimFingerprint(&in.Claims[i])
	}
	h := fnv.New64a()
	writeUint(h, uint64(in.StationID))
	writeUint(h, uint64(in.ProcessID))
	writeUint(h, uint64(in.ActiveStyleID))
	writeUint(h, in.NodeGeneration)
	writeUint(h, in.PlantGeneration)
	writeUint(h, uint64(len(in.Claims)))
	writeUint(h, claimsXOR)
	return strconv.FormatUint(h.Sum64(), 36)
}

// claimFingerprint is one claim's contribution: the fields the picture draws
// (CellClaim's list, so a column added there and not here would be a picture
// that changes while its version does not), the role, and the style and node
// that say which claim this is; a claim moved to another style is a
// different picture the moment either style runs.
func claimFingerprint(c *NodeClaim) uint64 {
	h := fnv.New64a()
	writeUint(h, uint64(c.StyleID))
	// Field by field, each in its own place, NUL-terminated: a list drops
	// blanks, so ("PLN_02", "") and ("", "PLN_02") would hash alike, and
	// without the NUL ("AB", "") and ("A", "B") would. NUL appears in no node
	// name or payload code.
	field := func(v string) {
		h.Write([]byte(v))
		h.Write([]byte{0})
	}
	field(c.CoreNodeName)
	field(string(c.SwapMode))
	field(c.PayloadCode)
	field(c.PairedCoreNode)
	field(c.InboundStaging)
	field(c.OutboundStaging)
	field(c.InboundSource)
	field(c.OutboundDestination)
	field(string(c.RefillBy))
	// Not a CellClaim column: a claim's role is what the composer derives a
	// fresh cell's role from.
	field(string(c.Role))
	// The chosen waypoints, each its own write as the columns are, in order
	// (the order is the route), with the count behind them.
	for _, lm := range c.KeyRoute {
		field(lm)
	}
	writeUint(h, uint64(len(c.KeyRoute)))
	return h.Sum64()
}

func writeUint(h interface{ Write([]byte) (int, error) }, v uint64) {
	var b [8]byte
	for i := range b {
		b[i] = byte(v >> (8 * i))
	}
	h.Write(b[:])
}

// BackPositionNames is every position any live claim of a process names as a
// partner slot: paired, inbound or outbound staging. An unused position is
// captioned "back position" from this set, because a cell's back slots are
// back slots under every style. It reads the claims its callers already
// hold. Live claims, not live styles: a position a flow stopped staging
// through loses the caption with the save that dropped it; "live" is the
// store's predicate, which the caller has applied.
// PIN: TestBackPositionNames_IsEveryPartnerSlotOfEveryLiveClaim.
func BackPositionNames(claims []NodeClaim) map[string]bool {
	out := map[string]bool{}
	for i := range claims {
		c := &claims[i]
		for _, name := range c.ExtensionPositions() {
			out[name] = true
		}
		for _, name := range []string{c.InboundStaging, c.OutboundStaging} {
			if name != "" {
				out[name] = true
			}
		}
	}
	return out
}
