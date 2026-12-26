package protocol

// bins_feed.go — the node-bins feed's wire types: the watch list an Edge
// publishes (SubjectBinsWatch) and the snapshot Core answers it with
// (SubjectBinsSnapshot, feed key FeedBins). The digests are in feeds.go. The
// contract is docs/wire-protocol.md's ("Node bins feed"); the Edge's half is
// shingo-edge/engine/node_bins.go, its copy shingo-edge/corecopy's, and Core's
// shingo-core/messaging/bins_feed.go.
// A row's count (DisplayUOP) is for display and outside the digest, so a count
// tick pushes nothing and nothing should decide on it; what a row derives from
// the count (Stocked, Partial) moves only at a crossing, and no time that
// moves is in a row, so two Edges watching the same nodes are sent the same rows.
// PIN: TestNodeBinsDigest_Golden

// BinWatchList is the sorted, de-duplicated list of Core node names one Edge's
// operator stations draw, with its digest.
type BinWatchList struct {
	// Digest is BinWatchDigest(Nodes). Core quotes it back as it arrived, in
	// the ack's Owned bins.watch family to an Edge that sends Owned, and does
	// not recompute it.
	Digest string `json:"digest"`
	// Nodes are the Core node names this edge's operator stations draw,
	// sorted, each once.
	Nodes []string `json:"nodes"`
}

// NodeBinsSnapshot is the bins at one Edge's watched nodes. ListDigest is the
// Digest of the BinWatchList it answers, as that list arrived. Digest is
// NodeBinsDigest of ListDigest, Rows and Groups, computed over the value sent,
// so the heartbeat compare tells a snapshot built for an older list from one
// built for the current list.
type NodeBinsSnapshot struct {
	// Digest is NodeBinsDigest of ListDigest, Rows and Groups, computed over
	// the value sent: the bins feed's digest.
	Digest string `json:"digest,omitempty"`
	// ListDigest is the Digest of the BinWatchList this answers, as it arrived.
	ListDigest string `json:"list_digest"`
	// Rows are one per watched name, in the list's order, each watched
	// group's member rows directly after it.
	Rows []NodeBinsRow `json:"rows"`
	// Groups are the outbound groups, with levels, of the consume loaders
	// that have a watched window; [] for a plant with no levels.
	Groups []NodeBinsGroup `json:"groups"`
}

// The values of NodeBinsRow.State.
const (
	// BinsStateUnknown: Core has no node by the name (never made, or renamed).
	BinsStateUnknown = "unknown"
	// BinsStateGroup: the node is a node group (type NGRP).
	BinsStateGroup = "group"
	// BinsStateEmpty: a node with no bin at it.
	BinsStateEmpty = "empty"
	// BinsStateOccupied: a node with a bin at it. Occupied is true exactly here.
	BinsStateOccupied = "occupied"
)

// NodeBinsRow is one place: a name on the watch list as the Edge sent it, or a
// member of a watched group, in the order NodeBinsSnapshot.Rows gives. No name
// appears twice: a member that is also watched keeps its own row at its own
// place.
//
// An occupied row alone sets the resident bin (BinID through HeldUOP), the
// node's bin with the highest id. A group row sets Bins and Inbound, and
// Members when the group is watched (a member that is itself a group is not
// expanded). An unknown row sets its name and State alone. TotesOnCart and
// TotesPerLayer are nil when unknown; 0 is a real count (tops & bottoms).
type NodeBinsRow struct {
	Node  string `json:"node"`
	State string `json:"state"`
	// Members is a watched group's members, each named "group.member", in the
	// order Core lists the group's non-synthetic children (by name).
	Members           []string `json:"members,omitempty"`
	Occupied          bool     `json:"occupied"`
	Bins              int      `json:"bins,omitempty"`
	BinID             int64    `json:"bin_id,omitempty"`
	BinLabel          string   `json:"bin_label,omitempty"`
	BinTypeCode       string   `json:"bin_type_code,omitempty"`
	Bare              bool     `json:"bare,omitempty"`
	PayloadCode       string   `json:"payload_code,omitempty"`
	Manifest          *string  `json:"manifest,omitempty"`
	ManifestConfirmed bool     `json:"manifest_confirmed"`
	// Epoch is the resident carrier's generation (bins.delta_epoch).
	Epoch int64 `json:"epoch,omitempty"`
	// PlacedSeq is the stamp of the node's latest placement but an upgrade's or
	// a claim's (Core's bin_placements, a cart set down at or taken off the node), which
	// the Edge compares with a seat's told stamp; 0 for none, for a group or an
	// unknown node, and from an older Core.
	PlacedSeq int64 `json:"placed_seq,omitempty"`
	// Stocked is the bin's count above zero. A count at or below zero is not
	// stocked; a count that moves and stays above zero changes nothing here.
	Stocked bool `json:"stocked"`
	// Partial is the count above zero and below UOPCapacity; false with no
	// capacity.
	Partial       bool `json:"partial"`
	TotesOnCart   *int `json:"totes_on_cart,omitempty"`
	TotesPerLayer *int `json:"totes_per_layer,omitempty"`
	// UOPCapacity is the capacity of the carrier's part, 0 with no part.
	// HeldSince, HeldFor and HeldUOP are set for a HELD partial only, an
	// unfinished carrier waiting in a partial home of its part to be called
	// back: when it entered the home (RFC 3339), the line whose claim keeps it
	// there, and its declared count. None of them ticks: nothing draws from a
	// held partial.
	UOPCapacity int    `json:"uop_capacity,omitempty"`
	HeldSince   string `json:"held_since,omitempty"`
	HeldFor     string `json:"held_for,omitempty"`
	HeldUOP     int    `json:"held_uop,omitempty"`
	// LockedAt is the bin hold's lock timestamp (RFC 3339) - the tile's
	// countdown reads it against the loader's dwell; empty is not held. Set
	// only for hold locks (locked_by 'hold'): a person's lock travels as
	// nothing.
	LockedAt string `json:"locked_at,omitempty"`
	// DisplayUOP is the carrier's count (bins.uop_remaining) as this row was
	// built, for a screen to show beside its part and for nothing to decide
	// on: NodeBinsDigest leaves it out, so a count tick pushes nothing and it
	// is as of the row's last push. Set on an occupied row whose carrier has a
	// part; nil from a Core that sends none, which a screen shows as no count,
	// never as 0.
	DisplayUOP *int `json:"display_uop,omitempty"`
	// Inbound is the live orders that will set a bin down at this node, at
	// their last drop or on the way to it, in order id order. This Edge does not
	// read it: Core asks what is coming as it sends the robots. An older Edge
	// does, for whether a keep-staged refill is on its way.
	Inbound []NodeBinsInbound `json:"inbound,omitempty"`
}

// NodeBinsInbound is one live order on its way to a row's node, one the
// dropoff gate counts (it holds a claimed bin, or is a dig leg not yet sent).
// OrderUUID is the Edge UUID of the order a station made: the order's own, or
// for a dig leg its parent's, the station's order the dig serves (a leg's own
// UUID is one Core minted, and no Edge has a row for it; Core's
// orders.ListInFlightByDeliveryNodes). It is the one key: an older Core also
// sends bin_type, payload and from, which the decoder drops.
// PIN: TestListInFlightByDeliveryNodes_ADigLegIsNamedByItsStationsOrder
type NodeBinsInbound struct {
	OrderUUID string `json:"order_uuid"`
}

// NodeBinsGroup is one outbound group, with levels, of a consume loader that
// has a watched window: what the group wants and what each watched cart is
// asked to go back as. A plant with no levels sends no groups.
type NodeBinsGroup struct {
	Group       string               `json:"group"`
	Wants       []NodeBinsWant       `json:"wants"`
	Assignments []NodeBinsAssignment `json:"assignments"`
}

// NodeBinsWant is how many of one thing a group wants: a bin type, and for a
// type with layer wants a height of it (Layers nil: the type, any height).
type NodeBinsWant struct {
	BinType string `json:"bin_type"`
	Layers  *int   `json:"layers,omitempty"`
	Want    int    `json:"want"`
}

// NodeBinsAssignment is what the cart at one watched window is asked to go
// back as.
//
// Group and NoneShort are Core's words for the card; the Edge routes nothing on them.
// Core re-aims the push at its door (plan.Planner.ChoosePush), and an Edge that does
// not know them ignores them, so Core deploys first.
type NodeBinsAssignment struct {
	Node    string `json:"node"`
	BinType string `json:"bin_type"`
	Layers  *int   `json:"layers,omitempty"`
	// Group is the group the choice is for, when that is not the group this line is
	// the wants of: a source of it, short of the type while the kanban is whole.
	Group string `json:"group,omitempty"`
	// NoneShort says no group of the line is short of this cart: BinType is blank, and
	// nothing is lit.
	NoneShort bool `json:"none_short,omitempty"`
}
