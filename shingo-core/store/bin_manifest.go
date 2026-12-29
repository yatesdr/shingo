package store

// bin_manifest.go: DB's manifest writes and its empty- and source-bin finders,
// each delegating to store/bins.

import (
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/reservations"
)

// SetBinManifest populates a bin's contents from a payload template.
func (db *DB) SetBinManifest(binID int64, manifestJSON string, payloadCode string, uopRemaining int) error {
	return bins.SetManifest(db.DB, binID, manifestJSON, payloadCode, uopRemaining)
}

// ConfirmBinManifest marks a bin's manifest as confirmed by an operator.
func (db *DB) ConfirmBinManifest(binID int64, producedAt string) error {
	return bins.ConfirmManifest(db.DB, binID, producedAt)
}

// FindEmptyBinOfType returns an empty carrier of one bin type, preferring the
// destination's zone, with the kanban fence applied; a zero fence excludes
// nothing (bins.EmptyFence.Empty). See bins.FindEmptyOfType and
// bins.FencedNodesCTE.
func (db *DB) FindEmptyBinOfType(binTypeCode, preferZone string, excludeNodeID int64,
	fence bins.EmptyFence, asker reservations.DigAsker, want domain.Height) (*bins.Bin, error) {
	return bins.FindEmptyOfType(db.DB, binTypeCode, preferZone, excludeNodeID, fence, asker, want)
}

// FindEmptyBinOfTypeOutsideGroup is gone: see bins.EmptyFence.OriginGroup.

// FindEmptyBinOfTypeInGroup returns an empty carrier of one bin type from within
// a node group. See bins.FindEmptyOfTypeInGroup.
func (db *DB) FindEmptyBinOfTypeInGroup(binTypeCode string, groupNodeID, excludeNodeID int64,
	asker reservations.DigAsker, want domain.Height) (*bins.Bin, error) {
	return bins.FindEmptyOfTypeInGroup(db.DB, binTypeCode, groupNodeID, excludeNodeID, asker, want)
}

// FindEmptyBinOfTypes / FindEmptyBinOfTypesInGroup are the typed finders for a
// SET of bin types. See bins.FindEmptyOfTypes and bins.FindEmptyOfTypesInGroup.
func (db *DB) FindEmptyBinOfTypes(binTypeCodes []string, preferZone string, excludeNodeID int64,
	fence bins.EmptyFence, asker reservations.DigAsker, want domain.Height) (*bins.Bin, error) {
	return bins.FindEmptyOfTypes(db.DB, binTypeCodes, preferZone, excludeNodeID, fence, asker, want)
}

func (db *DB) FindEmptyBinOfTypesInGroup(binTypeCodes []string, groupNodeID, excludeNodeID int64,
	asker reservations.DigAsker, want domain.Height) (*bins.Bin, error) {
	return bins.FindEmptyOfTypesInGroup(db.DB, binTypeCodes, groupNodeID, excludeNodeID, asker, want)
}

// EmptyFinderFirst is which of the carts ids the empty finders take first for
// want. See bins.EmptyFinderFirst.
func (db *DB) EmptyFinderFirst(want domain.Height, ids ...int64) (int64, error) {
	return bins.EmptyFinderFirst(db.DB, want, ids...)
}

// CountEmptyBinsOfTypeInGroup counts exactly what FindEmptyBinOfTypeInGroup can
// see — the same WHERE, interpolated by both. The level keeper's "resident"
// tally. See bins.CountEmptyOfTypeInGroup.
func (db *DB) CountEmptyBinsOfTypeInGroup(binTypeCode string, groupNodeID int64, h domain.Height) (int, error) {
	return bins.CountEmptyOfTypeInGroup(db.DB, binTypeCode, groupNodeID, h)
}

func (db *DB) CountEmptyBinsOfTypeInGroupExcludingNode(binTypeCode string, groupNodeID, excludeNodeID int64, h domain.Height) (int, error) {
	return bins.CountEmptyOfTypeInGroupExcludingNode(db.DB, binTypeCode, groupNodeID, excludeNodeID, h)
}

// FindSourceBinFIFO returns the FIFO-oldest sourceable bin of payloadCode,
// skipping bins at excludeNodeID when it is non-zero (bins.FindSourceFIFO).
func (db *DB) FindSourceBinFIFO(payloadCode string, excludeNodeID int64) (*bins.Bin, error) {
	return bins.FindSourceFIFO(db.DB, payloadCode, excludeNodeID)
}

// SetBinManifestFromTemplate is gone: use BinManifestService.SetFromTemplate.
