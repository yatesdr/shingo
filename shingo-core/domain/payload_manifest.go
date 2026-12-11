package domain

import (
	"time"

	"shingo/protocol"
)

// PayloadManifestItem is one line of a payload template: a part number and
// how many of it one assembly cycle consumes, optionally with a free-form
// description. A Payload's manifest is its items ordered by ID (insertion
// order). store/payloads aliases it as payloads.ManifestItem; the domain name
// is the long one so it doesn't collide with the bin-side ManifestEntry.
//
// PartsPerCycle is a ratio, not a count: an assembly consume setting, set by
// an engineer, that a press does not read; 1 for most parts. What a bin's
// count means per line is protocol.ManifestItem's; no count is stored on the
// line (ManifestEntry carries no quantity either).
type PayloadManifestItem struct {
	ID         int64  `json:"id"`
	PayloadID  int64  `json:"payload_id"`
	PartNumber string `json:"part_number"`
	// PartID is the FK to parts: a line that points at a part cannot name
	// something that is not one. Every write sets it (payloads.UpdateItem and
	// the line insert); zero is a line the migration did not re-point and no
	// one has edited since, whose part_number is read as its cat id
	// (store/payloads lineCATID).
	PartID int64 `json:"part_id,omitempty"`
	// CATID belongs to the part, not the line: read from the line's part, it
	// lets the entry form show a known part's controls identity beside its
	// number, and a caller may state one when originating a part (written to
	// the part, payloads.UpsertPart). payload_manifest has no catid column.
	CATID         string    `json:"catid,omitempty"`
	PartsPerCycle int64     `json:"parts_per_cycle"`
	Description   string    `json:"description"`
	CreatedAt     time.Time `json:"created_at"`
}

// ProtocolLines is a template's lines as the wire carries them
// (protocol.ManifestItem: part, ratio, description; the line and part ids and
// the part's CATID stay on Core), nil for none. It is the shape the count
// arithmetic reads (protocol.UOPRatio, protocol.LinePieces). Callers: the
// catalog feed (messaging catalogRows), CMS's per-line pieces (material
// postablePerUnit), the payload count guard (PayloadService.checkLines) and
// the UOP ratio reads (service uopRatiosOf,
// ThresholdCalculatorService.payloadRatio).
func ProtocolLines(items []*PayloadManifestItem) []protocol.ManifestItem {
	var lines []protocol.ManifestItem
	for _, l := range items {
		lines = append(lines, protocol.ManifestItem{
			PartNumber: l.PartNumber, PartsPerCycle: l.PartsPerCycle, Description: l.Description,
		})
	}
	return lines
}
