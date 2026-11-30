package binresolver

import (
	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// Store is the narrow store surface the resolvers read, declared on the
// consumer side: *store.DB satisfies it structurally, and a test drops a
// hand-rolled fake into DefaultResolver.DB or GroupResolver.DB to run the
// retrieve and store strategies without a database. plan.Reader embeds it.
// The check that *store.DB satisfies it lives in dispatch
// (binresolver_aliases.go), because this package may not import
// shingocore/store (depguard's planner rule in .golangci.yml).
type Store interface {
	// ListChildNodesUnlocked is the candidate read for every group scan: the
	// query leaves out lanes a dig holds, asked on behalf of asker, so an
	// expose dig does not hide its uncovered bin from the order it runs for
	// (store/reservations/dig_exclusion.go). ListChildNodes is the unfiltered
	// listing, for walks that are not lane scans.
	ListChildNodes(parentID int64) ([]*nodes.Node, error)
	ListChildNodesUnlocked(parentID int64, asker domain.DigAsker) ([]*nodes.Node, error)
	GetNode(id int64) (*nodes.Node, error)
	GetNodeProperty(nodeID int64, key string) string

	// Bin state at a node (for non-lane children). ListBinsByNodes is the bins
	// across several, in one statement: a loader's group's pool (scanLoaderGroup).
	ListBinsByNode(nodeID int64) ([]*bins.Bin, error)
	ListBinsByNodes(nodeIDs []int64) ([]*bins.Bin, error)
	CountBinsByNode(nodeID int64) (int, error)

	// The kanban level. ListKanbanLevels is the cap, its Want the effective
	// want; CountEmptyBinsOfTypeInGroup is what the group holds, the count the
	// level keeper subtracts from (bins.CountEmptyOfTypeInGroup), read rather
	// than recomputed so the keeper and the resolver give one answer to "how
	// full is this group". The store filter refuses a group at its level.
	ListKanbanLevels(groupNodeID int64) ([]nodes.KanbanLevel, error)
	CountEmptyBinsOfTypeInGroup(binTypeCode string, groupNodeID int64, h domain.Height) (int, error)
	// TopsAndBottomsWant is a level's tops & bottoms row (false: none), the cap
	// of its own line, read only for a cart at 0 (kanban.AtLevel).
	TopsAndBottomsWant(groupNodeID, binTypeID int64) (int, bool, error)
	// The same count with one node's carriers left out — the level after a
	// committed lift empties that node (ResolveStoreVacated).
	CountEmptyBinsOfTypeInGroupExcludingNode(binTypeCode string, groupNodeID, excludeNodeID int64, h domain.Height) (int, error)

	// In-flight orders (used for storage candidate screening).
	CountActiveOrdersByDeliveryNode(nodeName string) (int, error)
	CountActiveOrdersByDeliveryNodeExcluding(nodeName string, excludeID int64) (int, error)
	// SlotSpokenForByStranger is the claim door's refusal asked before the
	// claim: another order holds an active slot reservation on the node. The
	// flat-child arms ask it because their callers claim through ReserveSlot
	// (claimStoreSlot or the complex reserve), and a slot reservation is
	// exclusive per node.
	SlotSpokenForByStranger(nodeID, owner int64) (bool, error)

	// Lane-aware queries.
	ListLaneSlots(laneID int64) ([]*nodes.Node, error)
	CountBinsInLane(laneID int64) (int, error)
	FindSourceBinInLane(laneID int64, payloadCode string, owner int64) (*bins.Bin, error)
	FindStoreSlotInLane(laneID int64) (*nodes.Node, error)
	// FindStoreSlotInLaneExcluding is the owner-aware form the group resolvers
	// use, so a re-resolve sees the slot the asking order already holds: under
	// the blind form an order matches its own claim, reservation and
	// delivery_node, cannot see its slot, and gets the next one, shallower
	// (nodes.FindStoreSlotInLaneExcluding). excludeOrderID 0 is the blind form.
	FindStoreSlotInLaneExcluding(laneID, excludeOrderID int64) (*nodes.Node, error)
	FindOldestBuriedBin(laneID int64, payloadCode string) (*bins.Bin, *nodes.Node, error)
	FindBuriedBin(laneID int64, payloadCode string) (*bins.Bin, *nodes.Node, error)

	// LaneAcceptsInbound reports whether a lane's mouth currently has no hold
	// that conflicts with an inbound store (empty or inbound-only): the read
	// behind resolve-around, asked when a group enables that arm.
	LaneAcceptsInbound(laneID int64) (bool, error)

	// Effective constraint sets (payloads + bin types allowed at a node,
	// resolved through whatever inheritance rules the node graph uses).
	GetEffectivePayloads(nodeID int64) ([]*payloads.Payload, error)
	GetEffectiveBinTypes(nodeID int64) ([]*bins.BinType, error)

	// BinTypeForOrder is how a store resolution learns the carrier it places
	// from the order id its dig asker carries, not from a parameter
	// (store.DB.BinTypeForOrder). nil means "could not tell", which narrows
	// nothing; the state is the cart's, blank when no one cart gave the type.
	BinTypeForOrder(orderID int64, group string) (*int64, protocol.CarrierState, error)

	// BinTypeBareOf names the carrier a bare marker stands for: a marker is
	// admitted wherever its carrier is (bins.TypeAdmits). nil for a real type.
	BinTypeBareOf(binTypeID int64) (*int64, error)

	// LoadBinTypeRule is the part's carrier rule (payload_bin_types), the one
	// statement store.DB.LoadBinTypeRule reads, and none for a part-less ask.
	// The group scan reads it once, lazily, at its first flat child holding
	// bins, so a group's slot children ask the rule the lane mouth asks in SQL
	// (docs/ground-rules.md, rule 6): a lane-only group reads nothing more.
	LoadBinTypeRule(payloadCode string) (domain.BinTypeRule, error)
}
