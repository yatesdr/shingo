package binresolver

import "shingocore/store/bins"

// carrier_fence.go — THE ONE CARRIER QUESTION: may a cart of this type stand
// at this node.
//
// ONE LIST, ONE FUNCTION (owner, sixth answers item 5, 2026-11-28: "yeah id
// prefer one list"). A loader window had two carrier lists, its node's Allowed
// Bin Types and the loader page's own (bin_loader_home_bin_types), and its
// readers split between them: the group pick read the first, the window pulls
// both, a clear's spot and trade, a cancelled return into a loader and the
// loader's carrier mix only the second. Every one of them asks CarrierAllowedAt
// now, and the loader page reads and writes the node's list. Pins: dispatch
// TestOneCarrierList_TheWindowsListAsEveryReaderAnswers, engine
// TestStoreIntoLoader_TheBuffersCarrierListAsItAnswers.

// CarrierFenceDB is what the carrier question reads: a node's Allowed Bin
// Types, resolved through the node graph's inheritance
// (store.DB.GetEffectiveBinTypes), and the carrier a bare marker stands for.
type CarrierFenceDB interface {
	GetEffectiveBinTypes(nodeID int64) ([]*bins.BinType, error)
	BinTypeBareOf(binTypeID int64) (*int64, error)
}

// CarrierAllowedAt says whether a cart of type binTypeID may stand at nodeID.
// The node's Allowed Bin Types answer it: a node that declares none admits
// anything, and a declared list admits its members and each member's bare
// marker, since a marker is the same cart with no bin on it. The marker's
// carrier is read only after the direct match failed, so an unfenced or
// directly admitted type costs the list's one read.
//
// A READ FAILURE IS RETURNED, never read as an empty list (which admits). Each
// caller says what it does with one: the group pick refuses the slot and moves
// to the next, the capacity gate reports capacity-check-failed, a pull stops.
func CarrierAllowedAt(db CarrierFenceDB, nodeID, binTypeID int64) (bool, error) {
	bts, err := db.GetEffectiveBinTypes(nodeID)
	if err != nil {
		return false, err
	}
	if bins.TypeAdmits(bts, binTypeID, nil) {
		return true, nil
	}
	bareOf, err := db.BinTypeBareOf(binTypeID)
	if err != nil {
		return false, err
	}
	return bareOf != nil && bins.TypeAdmits(bts, binTypeID, bareOf), nil
}

// FenceReads is CarrierFenceDB for one decision that asks CarrierAllowedAt of
// many node and cart pairs (a window pull, the surplus arm, a loader's carrier
// mix, a move's destination): each node's list and each type's carrier are read
// once however many pairs ask. The zero value over DB is ready; it lives for
// one decision, so a list it read cannot outlive the decision that read it.
type FenceReads struct {
	DB     CarrierFenceDB
	lists  map[int64][]*bins.BinType
	bareOf map[int64]*int64
}

// GetEffectiveBinTypes is the node's Allowed Bin Types, read once.
func (r *FenceReads) GetEffectiveBinTypes(nodeID int64) ([]*bins.BinType, error) {
	if bts, ok := r.lists[nodeID]; ok {
		return bts, nil
	}
	bts, err := r.DB.GetEffectiveBinTypes(nodeID)
	if err != nil {
		return nil, err
	}
	if r.lists == nil {
		r.lists = map[int64][]*bins.BinType{}
	}
	r.lists[nodeID] = bts
	return bts, nil
}

// BinTypeBareOf is the type's carrier (nil for a real type), read once.
func (r *FenceReads) BinTypeBareOf(binTypeID int64) (*int64, error) {
	if of, ok := r.bareOf[binTypeID]; ok {
		return of, nil
	}
	of, err := r.DB.BinTypeBareOf(binTypeID)
	if err != nil {
		return nil, err
	}
	if r.bareOf == nil {
		r.bareOf = map[int64]*int64{}
	}
	r.bareOf[binTypeID] = of
	return of, nil
}
