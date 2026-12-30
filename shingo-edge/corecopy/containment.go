package corecopy

import (
	"slices"

	"shingo/protocol"
)

// containment.go: the held copy of Core's containment feed.

// SetContainment puts snap in the copy the readers see and reports whether it is
// another than the one held. Its digest is held after it (Hold).
func (c *Copies) SetContainment(snap *protocol.ContainmentSnapshot) (changed bool) {
	changed = c.Digest(protocol.FeedContainment) != snap.Digest || c.containment.Load() == nil
	c.containment.Store(snap)
	return changed
}

func (c *Copies) restoreContainment(body string) error {
	snap, err := KeptBody(body, func(s *protocol.ContainmentSnapshot) string { return s.Digest })
	if err != nil {
		return err
	}
	c.containment.Store(snap)
	return nil
}

// Containment is the containment copy as held, whatever its age; nil for none.
func (c *Copies) Containment() *protocol.ContainmentSnapshot { return c.containment.Load() }

// ActableContainment is the containment copy when it may be decided from, else
// nil and Actable's reason. The feed is plant-wide, so there is no watch list to
// answer.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (c *Copies) ActableContainment() (*protocol.ContainmentSnapshot, string) {
	snap := c.containment.Load()
	if ok, why := c.actable(protocol.FeedContainment, snap != nil, "", ""); !ok {
		return nil, why
	}
	return snap, ""
}

// HeldBin is binID's row on the held list, whatever its age, held false when the
// list does not have it. known is false with no list.
func (c *Copies) HeldBin(binID int64) (row protocol.HeldBinRow, held, known bool) {
	snap := c.containment.Load()
	if snap == nil {
		return row, false, false
	}
	for _, r := range snap.HeldBins {
		if r.BinID == binID {
			return r, true, true
		}
	}
	return row, false, true
}

// HeldBinNamesLoad reports whether the held list names a load, as only a Core
// that checks one does (corelink.Link.ChecksLate).
func (c *Copies) HeldBinNamesLoad() bool {
	snap := c.containment.Load()
	return snap != nil && slices.ContainsFunc(snap.HeldBins, func(b protocol.HeldBinRow) bool { return b.Epoch != 0 })
}
