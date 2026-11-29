package binresolver

import (
	"errors"
	"shingo/protocol"
	"shingocore/domain"

	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// fakeStore is an in-memory Store used by the algorithm unit tests.
// It is intentionally dumb: every method reads a map and returns.
// Complex lane queries (FindSourceBinInLane, FindStoreSlotInLane,
// FindOldestBuriedBin, FindBuriedBin) are driven by per-lane fixtures
// set up by each test — the fake does not re-implement slot-ordering
// logic, it just replays what the real DB would return.
//
// Kept tiny on purpose. If a test needs a condition the fake does not
// model (e.g. a partial error from a specific method), add it inline
// in that test rather than growing this struct.
type fakeStore struct {
	// kanbanLevels / emptyCounts drive the MG4-1 level filter. Absent means
	// "not a kanban", which is the default and the plant-wide truth.
	kanbanLevels    map[int64][]nodes.KanbanLevel
	kanbanLevelsErr error
	emptyCounts     map[groupKey]int
	emptyCountErr   error
	// emptiesAt: counted empties standing on one node (keyed {nodeID, code}),
	// which the excluding count subtracts.
	emptiesAt map[groupKey]int
	// activeByOrder: the order an activeByDelivery entry belongs to, so the
	// excluding count can leave the asker out.
	activeByOrder map[string]int64

	// Basic lookup tables.
	nodes            map[int64]*nodes.Node
	children         map[int64][]*nodes.Node // parentID -> children
	bins             map[int64][]*bins.Bin   // nodeID -> bins at node
	props            map[int64]map[string]string
	binCounts        map[int64]int  // nodeID -> CountBinsByNode value
	activeByDelivery map[string]int // node name -> CountActiveOrdersByDeliveryNode
	laneSlots        map[int64][]*nodes.Node
	laneBinCounts    map[int64]int
	effPayloads      map[int64][]*payloads.Payload
	effBinTypesErr   error // injected read failure; see TestBinTypeAllowed_ReadFailureRefuses
	effBinTypes      map[int64][]*bins.BinType
	// orderBinTypes answers BinTypeForOrder per order id; absent = "could not
	// tell", which is the untyped resolve every test predating the derivation got.
	orderBinTypes   map[int64]int64
	orderBinTypeErr error // injected read failure; the derivation must not refuse on it
	// orderStates is the cart's state BinTypeForOrder answers beside the type.
	orderStates map[int64]protocol.CarrierState
	// tbRows are the tops & bottoms rows by bin type id (any group);
	// tbRowReads counts TopsAndBottomsWant's reads.
	tbRows     map[int64]int
	tbRowReads int
	// tbCounts are the carts at 0 per group and type, the count asked at
	// TopsAndBottomsOnly; emptyCounts answers every other height.
	tbCounts map[groupKey]int
	// bareOf maps a bare marker to its carrier; absent = a real type.
	bareOf map[int64]int64
	// rules answers LoadBinTypeRule per part; absent = no rows, the zero rule.
	// ruleErr is an injected read failure; ruleReads counts the reads.
	rules     map[string]domain.BinTypeRule
	ruleErr   error
	ruleReads int

	// Lane query fixtures.
	//
	// Nil entries mean "lane is empty / no slot / no match" — the fake
	// returns a sentinel error so the caller's "err != nil, continue"
	// branch is exercised.
	sourceInLane map[int64]*bins.Bin // laneID -> source bin
	storeSlot    map[int64]*nodes.Node
	oldestBuried map[int64]laneBuried
	buriedAny    map[int64]laneBuried

	// Resolve-around: laneID -> LaneAcceptsInbound. Absent = true (an empty lane
	// is compatible), so only tests that exercise resolve-around set it.
	laneAccepts map[int64]bool

	// digLocked: lanes a dig currently holds. In production this is a durable
	// mouth row, and ListChildNodesUnlocked filters on it in SQL — so a locked
	// lane is never a candidate rather than being one the resolver has to
	// remember to skip. The fake models it the same way: as data the candidate
	// read filters, not as an object the resolver consults.
	digLocked map[int64]int64
}

type laneBuried struct {
	bin  *bins.Bin
	slot *nodes.Node
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		nodes:            map[int64]*nodes.Node{},
		children:         map[int64][]*nodes.Node{},
		bins:             map[int64][]*bins.Bin{},
		props:            map[int64]map[string]string{},
		binCounts:        map[int64]int{},
		activeByDelivery: map[string]int{},
		laneSlots:        map[int64][]*nodes.Node{},
		laneBinCounts:    map[int64]int{},
		effPayloads:      map[int64][]*payloads.Payload{},
		effBinTypes:      map[int64][]*bins.BinType{},
		sourceInLane:     map[int64]*bins.Bin{},
		storeSlot:        map[int64]*nodes.Node{},
		oldestBuried:     map[int64]laneBuried{},
		buriedAny:        map[int64]laneBuried{},
		laneAccepts:      map[int64]bool{},
		digLocked:        map[int64]int64{},
	}
}

// setProp is a small convenience used by tests to initialize node
// properties (retrieve_algorithm, store_algorithm, etc.).
func (f *fakeStore) setProp(nodeID int64, key, value string) {
	if f.props[nodeID] == nil {
		f.props[nodeID] = map[string]string{}
	}
	f.props[nodeID][key] = value
}

// --- Store interface ---------------------------------------------------

func (f *fakeStore) ListChildNodes(parentID int64) ([]*nodes.Node, error) {
	return f.children[parentID], nil
}

func (f *fakeStore) ListChildNodesUnlocked(parentID int64, asker reservations.DigAsker) ([]*nodes.Node, error) {
	var out []*nodes.Node
	for _, c := range f.children[parentID] {
		// The one predicate, same as production. A fake that hard-coded
		// "dig-held means excluded" would model the DEFECT rather than the
		// query, and every owner-exemption test would pass against it wrongly.
		if asker.ExcludedBy(f.digLocked[c.ID]) {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// lockLaneForDig marks a lane dig-held, the fixture equivalent of a dig mouth
// row existing. Replaces the removed `ll := NewLaneLock(); ll.TryLock(lane, order)` — the
// resolver no longer holds a lock object to ask, so the fixture sets the state
// the candidate query reads.
func (f *fakeStore) lockLaneForDig(laneID int64) {
	f.lockLaneForDigBy(laneID, fixtureForeignDigOwner)
}

// fixtureForeignDigOwner is the owner lockLaneForDig attributes a hold to when
// the test does not care whose it is. It must be non-zero (zero means "no dig")
// and must not collide with an order id a test asks WITH, or the fixture would
// silently grant an exemption nobody asked for.
const fixtureForeignDigOwner = int64(999_000)

// lockLaneForDigBy marks a lane dig-held BY a named order, for the tests that
// turn on whether the asker owns it.
func (f *fakeStore) lockLaneForDigBy(laneID, owner int64) {
	f.digLocked[laneID] = owner
}

func (f *fakeStore) GetNode(id int64) (*nodes.Node, error) {
	n, ok := f.nodes[id]
	if !ok {
		return nil, errors.New("node not found")
	}
	return n, nil
}

func (f *fakeStore) GetNodeProperty(nodeID int64, key string) string {
	return f.props[nodeID][key]
}

func (f *fakeStore) ListBinsByNode(nodeID int64) ([]*bins.Bin, error) {
	return f.bins[nodeID], nil
}

func (f *fakeStore) ListBinsByNodes(nodeIDs []int64) ([]*bins.Bin, error) {
	var out []*bins.Bin
	for _, id := range nodeIDs {
		out = append(out, f.bins[id]...)
	}
	return out, nil
}

func (f *fakeStore) CountBinsByNode(nodeID int64) (int, error) {
	// Prefer the explicit override; fall back to len(bins[nodeID]).
	if c, ok := f.binCounts[nodeID]; ok {
		return c, nil
	}
	return len(f.bins[nodeID]), nil
}

func (f *fakeStore) CountActiveOrdersByDeliveryNode(nodeName string) (int, error) {
	return f.activeByDelivery[nodeName], nil
}

// CountActiveOrdersByDeliveryNodeExcluding reads activeByDelivery less any entry
// activeByOrder attributes to the excluded order — how the vacated-slot tests
// say "this traffic is the asker's own".
// SlotSpokenForByStranger: the fake carries no reservations.
func (f *fakeStore) SlotSpokenForByStranger(int64, int64) (bool, error) { return false, nil }

func (f *fakeStore) CountActiveOrdersByDeliveryNodeExcluding(nodeName string, excludeID int64) (int, error) {
	n := f.activeByDelivery[nodeName]
	if f.activeByOrder[nodeName] == excludeID && excludeID != 0 && n > 0 {
		n--
	}
	return n, nil
}

func (f *fakeStore) ListLaneSlots(laneID int64) ([]*nodes.Node, error) {
	return f.laneSlots[laneID], nil
}

func (f *fakeStore) CountBinsInLane(laneID int64) (int, error) {
	return f.laneBinCounts[laneID], nil
}

func (f *fakeStore) FindSourceBinInLane(laneID int64, payloadCode string, _ int64) (*bins.Bin, error) {
	b := f.sourceInLane[laneID]
	if b == nil {
		return nil, errors.New("no source bin")
	}
	if payloadCode != "" && b.PayloadCode != payloadCode {
		return nil, errors.New("payload mismatch")
	}
	return b, nil
}

func (f *fakeStore) FindStoreSlotInLane(laneID int64) (*nodes.Node, error) {
	return f.FindStoreSlotInLaneExcluding(laneID, 0)
}

// FindStoreSlotInLaneExcluding is the owner-aware form. The fake has no
// per-order holds to exempt, so the owner makes no difference to its answer —
// which is the point: these tests are about the group resolvers' RANKING, and
// the exemption is exercised against a real database in the lane-gate suite.
func (f *fakeStore) FindStoreSlotInLaneExcluding(laneID, _ int64) (*nodes.Node, error) {
	s := f.storeSlot[laneID]
	if s == nil {
		return nil, errors.New("lane full")
	}
	return s, nil
}

func (f *fakeStore) FindOldestBuriedBin(laneID int64, payloadCode string) (*bins.Bin, *nodes.Node, error) {
	lb, ok := f.oldestBuried[laneID]
	if !ok || lb.bin == nil {
		return nil, nil, nil
	}
	if payloadCode != "" && lb.bin.PayloadCode != payloadCode {
		return nil, nil, nil
	}
	return lb.bin, lb.slot, nil
}

func (f *fakeStore) FindBuriedBin(laneID int64, payloadCode string) (*bins.Bin, *nodes.Node, error) {
	lb, ok := f.buriedAny[laneID]
	if !ok || lb.bin == nil {
		return nil, nil, nil
	}
	if payloadCode != "" && lb.bin.PayloadCode != payloadCode {
		return nil, nil, nil
	}
	return lb.bin, lb.slot, nil
}

func (f *fakeStore) GetEffectivePayloads(nodeID int64) ([]*payloads.Payload, error) {
	return f.effPayloads[nodeID], nil
}

func (f *fakeStore) GetEffectiveBinTypes(nodeID int64) ([]*bins.BinType, error) {
	if f.effBinTypesErr != nil {
		return nil, f.effBinTypesErr
	}
	return f.effBinTypes[nodeID], nil
}

func (f *fakeStore) LaneAcceptsInbound(laneID int64) (bool, error) {
	if v, ok := f.laneAccepts[laneID]; ok {
		return v, nil
	}
	return true, nil // default: empty lane is compatible
}

func (f *fakeStore) BinTypeBareOf(binTypeID int64) (*int64, error) {
	if id, ok := f.bareOf[binTypeID]; ok {
		return &id, nil
	}
	return nil, nil
}

func (f *fakeStore) LoadBinTypeRule(payloadCode string) (domain.BinTypeRule, error) {
	f.ruleReads++
	if f.ruleErr != nil {
		return domain.BinTypeRule{}, f.ruleErr
	}
	return f.rules[payloadCode], nil
}

// BinTypeForOrder defaults to "could not tell", which is what an order with
// no bin and no holds answers in production and what leaves every pre-existing
// resolver test untyped — the state they were all written in.
func (f *fakeStore) BinTypeForOrder(orderID int64, group string) (*int64, protocol.CarrierState, error) {
	if f.orderBinTypeErr != nil {
		return nil, "", f.orderBinTypeErr
	}
	if id, ok := f.orderBinTypes[orderID]; ok {
		return &id, f.orderStates[orderID], nil
	}
	return nil, "", nil
}

// TopsAndBottomsWant answers from tbRows and counts the reads.
func (f *fakeStore) TopsAndBottomsWant(_, binTypeID int64) (int, bool, error) {
	f.tbRowReads++
	want, ok := f.tbRows[binTypeID]
	return want, ok, nil
}

// Compile-time check: *fakeStore satisfies Store.
var _ Store = (*fakeStore)(nil)

// ── The kanban level (MG4-1) ──────────────────────────────────────
//
// Both default to "no level declared", which is what every group in every plant
// is today — so every existing resolver test keeps its behaviour without being
// told about levels at all. A test that wants the cap sets kanbanLevels.

func (f *fakeStore) ListKanbanLevels(groupNodeID int64) ([]nodes.KanbanLevel, error) {
	if f.kanbanLevelsErr != nil {
		return nil, f.kanbanLevelsErr
	}
	return f.kanbanLevels[groupNodeID], nil
}

func (f *fakeStore) CountEmptyBinsOfTypeInGroup(binTypeCode string, groupNodeID int64, h domain.Height) (int, error) {
	if f.emptyCountErr != nil {
		return 0, f.emptyCountErr
	}
	if h == protocol.TopsAndBottomsOnly {
		return f.tbCounts[groupKey{groupNodeID, binTypeCode}], nil
	}
	return f.emptyCounts[groupKey{groupNodeID, binTypeCode}], nil
}

// CountEmptyBinsOfTypeInGroupExcludingNode is the group count less the empties
// emptiesAt says stand on the excluded node.
func (f *fakeStore) CountEmptyBinsOfTypeInGroupExcludingNode(binTypeCode string, groupNodeID, excludeNodeID int64, _ domain.Height) (int, error) {
	if f.emptyCountErr != nil {
		return 0, f.emptyCountErr
	}
	return f.emptyCounts[groupKey{groupNodeID, binTypeCode}] - f.emptiesAt[groupKey{excludeNodeID, binTypeCode}], nil
}

type groupKey struct {
	group int64
	code  string
}
