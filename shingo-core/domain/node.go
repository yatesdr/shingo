package domain

import "time"

// TransitNodeName is the well-known name of the synthetic node that holds bins
// while they are physically in transit between their source and destination.
// Its row is synthetic, and the synthetic half of the shared sourcing
// predicate (helpers.BinAtLiveNodeSQL) excludes it for every reader that
// composes it, so an in-flight bin is not claimed by another order.
const TransitNodeName = "_TRANSIT"

// Node is any addressable location in the facility graph: storage slots,
// lanes, group-level aggregates and synthetic routing parents. The graph is a
// forest keyed by ParentID; Depth is the tree depth from the nearest root,
// kept by the store. The joined NodeTypeCode and ParentName are filled by
// every SELECT in store/nodes (LEFT JOINs on node_types and on nodes), since
// every rendering path uses at least one of them.
type Node struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// DisplayName is the name a person reads, editable on the Nodes page;
	// empty renders Name. Name is the fleet's identity and should not be
	// edited from shingo (the page sends it back unchanged, though
	// /nodes/update writes a name it is sent): scene sync matches nodes to the
	// fleet's locations by name, so a renamed top-level node is deleted on the
	// next sync, stranding what keyed on it, and a renamed node in a group or
	// lane gains a twin under the fleet's name (scenesync.SyncFleetNodes).
	DisplayName string    `json:"display_name"`
	IsSynthetic bool      `json:"is_synthetic"`
	Zone        string    `json:"zone"`
	Enabled     bool      `json:"enabled"`
	Depth       *int      `json:"depth,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	NodeTypeID  *int64    `json:"node_type_id,omitempty"`
	ParentID    *int64    `json:"parent_id,omitempty"`
	// ClaimedBy is the order that has atomically claimed this node as a
	// destination slot (the store dual of bins.claimed_by); nil when
	// unclaimed. Slot selection skips claimed slots; the dispatch-time CAS
	// (nodes.ClaimSlotTx) is the authority that prevents two orders
	// dispatching into the same slot.
	ClaimedBy *int64 `json:"claimed_by,omitempty"`
	// Joined fields
	NodeTypeCode string `json:"node_type_code,omitempty"`
	ParentName   string `json:"parent_name,omitempty"`
	// Pin is the part pinned to this node when it is a home of a live dedicated
	// loader (bin_loader_homes.payload_code): "" for a buffer, a home with no
	// part yet, or a node that is no such position. LoaderHome says it is such
	// a home, pinned or not. A group's child list fills them
	// (store.DB.ListChildNodesUnlocked and the group slot state's
	// ChildrenUnlocked, the group pick's candidates: nodes.LoaderPinJoin), for
	// the group pick to read; every other read of a node leaves them zero,
	// which is not "unpinned".
	Pin        string `json:"-"`
	LoaderHome bool   `json:"-"`
}
