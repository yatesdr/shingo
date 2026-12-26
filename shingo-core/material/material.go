package material

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/cms"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// errCMSBoundaryCycle is returned by FindCMSBoundary when the parent
// chain revisits a node. It reaches the caller as an error and not as
// a nil node: a malformed tree is a failure to locate the boundary,
// which is a different answer from "this node has no boundary above
// it".
var errCMSBoundaryCycle = errors.New("cms boundary: parent chain cycle")

// MovementEvent is the minimal bin-movement payload the material package needs
// to log a movement between CMS boundaries: the subset of engine.BinUpdatedEvent
// the engine wrapper builds it from (BinID, FromNodeID, ToNodeID), and who moved
// the bin.
type MovementEvent struct {
	BinID      int64
	FromNodeID int64
	ToNodeID   int64
	// RobotID and OrderID name who moved the bin. They arrive on the event
	// because the bin's claim is already released when it fires (PIN:
	// TestBuildMovement_StampsRobotIDAndOrderID).
	RobotID string
	OrderID int64
}

// CMSStoreroomProperty is the node property that makes a node a CMS boundary
// and carries the storeroom code CMS knows it by ("SM01", "MAN", "DOCK").
//
// ONE PROPERTY, TWO ANSWERS, NO DEFAULT. Presence means "this is a boundary"
// and its value is where; absence means "not a boundary". A node is never a
// boundary because of where it sits in the tree.
const CMSStoreroomProperty = "cms_storeroom"

// CountCMSBoundaries returns how many nodes carry the cms_storeroom property:
// the one count, beside the property name it keys on, that the startup warning
// and the health surface both ask, since it decides whether a plant reads as
// unconfigured or as broken. Zero is a legitimate state, not an error: a plant
// between configuring the endpoint and tagging its nodes.
func CountCMSBoundaries(db *sql.DB) (int, error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM node_properties WHERE key = $1`,
		CMSStoreroomProperty).Scan(&n); err != nil {
		return 0, fmt.Errorf("count cms boundaries: %w", err)
	}
	return n, nil
}

// FindCMSBoundary walks up the parent chain from nodeID and returns the nearest
// synthetic ancestor (or self) tagged with cms_storeroom, with that storeroom's
// code. It is fail-closed at every depth: an untagged node is no boundary,
// wherever it sits (PIN: TestFindCMSBoundary_UntaggedSyntheticRootIsNotABoundary).
// It returns (nil, "", nil) when the walk reaches a root with no tagged ancestor,
// and (nil, "", err) when a Store call fails or the walk finds a cycle: "the
// lookup failed" is not "there is no boundary here", and a caller that cannot
// tell them apart books nothing for a real move.
func FindCMSBoundary(s Store, nodeID int64) (*nodes.Node, string, error) {
	visited := make(map[int64]bool)
	currentID := nodeID
	for {
		if visited[currentID] {
			return nil, "", errCMSBoundaryCycle
		}
		visited[currentID] = true

		node, err := s.GetNode(currentID)
		if err != nil {
			return nil, "", err
		}

		if node.IsSynthetic {
			code, err := s.GetNodePropertyOrError(node.ID, CMSStoreroomProperty)
			if err != nil {
				return nil, "", err
			}
			if code != "" {
				return node, code, nil
			}
		}

		if node.ParentID == nil {
			return nil, "", nil
		}
		currentID = *node.ParentID
	}
}

// BuildMovementTransactions returns the CMS transaction rows to record when a
// bin moves between two nodes whose CMS boundaries differ: a negative delta for
// the bin leaving the source boundary, a positive one for its arrival at the
// destination. A nil slice and nil error means nothing to record (one boundary
// on both sides, neither side tagged, no manifest, no template, or a drained bin).
//
// The second return names the manifest lines that crossed a boundary and could
// not be counted. It is not the error: an error means the build could not be
// attempted, an uncounted line that part of the answer is missing, and neither
// can be read from the row count. Both are losses the caller must make loud.
func BuildMovementTransactions(s Store, ev MovementEvent) ([]*cms.Transaction, *UncountedLines, error) {
	// The storeroom code is stamped onto the row here, where the walk already
	// found it. Carrying it forward rather than re-deriving it downstream is
	// what lets the wire layer be a pure struct-to-struct map: a translator
	// that had to look up "which storeroom is node 41" would need the node tree
	// and a database, and would stop being testable as a table of inputs.
	var srcBoundary, dstBoundary *nodes.Node
	var srcLocation, dstLocation *nodes.Node
	var srcStoreroom, dstStoreroom string
	if ev.FromNodeID != 0 {
		b, code, err := FindCMSBoundary(s, ev.FromNodeID)
		if err != nil {
			return nil, nil, err
		}
		srcBoundary, srcStoreroom = b, code
		// EACH SIDE CARRIES ITS OWN PLACE. Looked up only when this side has a
		// boundary, because a side with no boundary emits no row and the
		// lookup would be a query for a value nothing reads.
		if b != nil {
			if srcLocation, err = s.GetNode(ev.FromNodeID); err != nil {
				return nil, nil, err
			}
		}
	}
	if ev.ToNodeID != 0 {
		b, code, err := FindCMSBoundary(s, ev.ToNodeID)
		if err != nil {
			return nil, nil, err
		}
		dstBoundary, dstStoreroom = b, code
		if b != nil {
			if dstLocation, err = s.GetNode(ev.ToNodeID); err != nil {
				return nil, nil, err
			}
		}
	}

	srcID := int64(0)
	dstID := int64(0)
	if srcBoundary != nil {
		srcID = srcBoundary.ID
	}
	if dstBoundary != nil {
		dstID = dstBoundary.ID
	}
	if srcID == dstID {
		return nil, nil, nil
	}

	c, err := readBinContents(s, ev.BinID, nil)
	if err != nil || c == nil {
		return nil, nil, err
	}

	// The order comes from the event, not bin.ClaimedBy, which ApplyArrival has
	// released before the event fires.
	var orderID *int64
	if ev.OrderID != 0 {
		id := ev.OrderID
		orderID = &id
	}

	var txns []*cms.Transaction
	txns = append(txns, rowsAtBoundary(c, srcBoundary, srcLocation, srcStoreroom, -1, // leaving  → negative delta
		cms.SourceTypeMovement, orderID, ev.RobotID)...)
	txns = append(txns, rowsAtBoundary(c, dstBoundary, dstLocation, dstStoreroom, +1, // arriving → positive delta
		cms.SourceTypeMovement, orderID, ev.RobotID)...)

	report := c.report()
	if len(txns) == 0 {
		return nil, report, nil
	}
	return txns, report, nil
}

// ClearEvent is the minimal payload a CLEAR needs in order to book the
// departure of a bin's contents: which bin, and the node it is standing on.
//
// IT CARRIES NO ROBOT AND NO ORDER, and that is the difference from
// MovementEvent rather than an omission. A clear is a person at a station
// emptying a carrier — the unloader taking material out of the supermarket and
// into another CMS zone — so there is no AMR to name in Resource and no order
// to key it to. Inventing either would be a claim about the plant that is not
// true.
type ClearEvent struct {
	BinID  int64
	NodeID int64
	// Held is what the bin holds where the clear brings a count of it the row
	// does not have yet; nil is the row's.
	Held *int
}

// BuildClearTransactions returns the CMS transaction rows to record when the bin
// at nodeID is CLEARED, the unloader's door. It is one-sided by design: shingo
// does not know which CMS zone the material went to, so it books only the
// departure it sees, and CMS credits the destination by its own logic. A nil
// slice means nothing to record: no boundary (an untagged clear is invisible to
// CMS), a drained bin, or no manifest and no template. The boundary is resolved
// before the bin is read, so nothing downstream can fail at a site that tagged
// nothing (PIN: TestBuildClear_UntaggedNodeProducesNothing). The second return
// is BuildMovementTransactions'; here the loss is worse, because the clear
// destroys the contents the count would have come from.
func BuildClearTransactions(s Store, ev ClearEvent) ([]*cms.Transaction, *UncountedLines, error) {
	boundary, storeroom, err := FindCMSBoundary(s, ev.NodeID)
	if err != nil {
		// THREE-VALUED, AND THE CALLER MUST NOT COLLAPSE IT. A failed lookup is
		// not "no boundary": read that way, a transient database error books
		// nothing for material that physically left the storeroom, and the
		// clear that destroys the evidence still succeeds.
		return nil, nil, err
	}
	if boundary == nil {
		return nil, nil, nil
	}

	c, err := readBinContents(s, ev.BinID, ev.Held)
	if err != nil || c == nil {
		return nil, nil, err
	}

	// The node the clear happened on is the rows' location.
	location, err := s.GetNode(ev.NodeID)
	if err != nil {
		return nil, nil, err
	}

	txns := rowsAtBoundary(c, boundary, location, storeroom, -1, cms.SourceTypeClear, nil, "")
	report := c.report()
	if len(txns) == 0 {
		return nil, report, nil
	}
	return txns, report, nil
}

// binContents is what a bin comes to at emission time: the carrier itself, the
// manifest lines it names, how many of each line's part one unit of the bin's
// count is (postablePerUnit), and the lines the template could not count.
//
// ONE DERIVATION, TWO CALLERS. A movement and a clear ask the same question of
// a bin — what is in it, and how much of each — and differ only in which
// boundaries the answer is booked against and with what sign. A second copy of
// the quantity maths is a second place for it to drift from the template.
type binContents struct {
	bin       *bins.Bin
	items     []bins.ManifestEntry
	perUnit   map[string]int64
	uncounted []string
}

// readBinContents resolves a bin and the template its counts derive from.
//
// (nil, nil) means there is nothing any boundary could book, for a reason that
// is not a failure: the bin has no manifest lines, or no template to count them
// by. Those are different from an error, which means the question could not be
// answered at all. held is ClearEvent.Held.
func readBinContents(s Store, binID int64, held *int) (*binContents, error) {
	bin, err := s.GetBin(binID)
	if err != nil {
		return nil, err
	}
	if held != nil {
		counted := *bin
		counted.UOPRemaining, bin = *held, &counted
	}

	// An unparseable manifest fails the question; it is not an answer of
	// "no parts", which would book zero rows for a real move.
	parsed, err := bin.ParseManifest()
	if err != nil {
		return nil, err
	}
	if parsed == nil || len(parsed.Items) == 0 {
		return nil, nil
	}

	// The count is derived, not read: the manifest lists which parts are in
	// the carrier, and how many of each is uop_remaining times the line's share
	// of a unit (postablePerUnit), computed here at emission.
	perUnit, err := postablePerUnit(s, bin.PayloadCode)
	if err != nil {
		return nil, err
	}
	if perUnit == nil {
		// No template to count by. Skipping is deliberate: a movement row
		// with a guessed quantity is worse than no row, because it is
		// indistinguishable from a measured one once it reaches CMS.
		return nil, nil
	}

	// The lines the template cannot count are decided once for the bin, not per
	// boundary, so one unknown part is not reported twice. A drained bin is not
	// an uncountable one: its counts are non-positive for a reason the template
	// answered (PIN: TestBuildMovement_DrainedBinIsNotUncountable).
	var uncounted []string
	if bin.Stocked() {
		for _, m := range parsed.Items {
			if perUnit[m.PartNumber] <= 0 {
				uncounted = append(uncounted, m.PartNumber)
			}
		}
	}

	return &binContents{bin: bin, items: parsed.Items, perUnit: perUnit, uncounted: uncounted}, nil
}

// report names the uncounted lines for the caller's counter, or nil when every
// line that crossed was counted.
func (c *binContents) report() *UncountedLines {
	if len(c.uncounted) == 0 {
		return nil
	}
	return &UncountedLines{PayloadCode: c.bin.PayloadCode, CatIDs: c.uncounted}
}

// rowsAtBoundary turns a bin's countable lines into one transaction per line at
// boundary, signed by sign. A nil boundary yields nothing, so a caller with only
// one tagged endpoint passes the other one nil rather than branching.
func rowsAtBoundary(c *binContents, boundary *nodes.Node, location *nodes.Node,
	storeroom string, sign int64,
	sourceType string, orderID *int64, robotID string) []*cms.Transaction {
	if boundary == nil {
		return nil
	}
	// The location is this side's own node, not the boundary (often a group,
	// which is no place) and not the other side's. A nil location leaves the
	// fields empty rather than falling back to the boundary.
	var locationID int64
	var locationName string
	if location != nil {
		locationID, locationName = location.ID, location.Name
	}
	var txns []*cms.Transaction
	for _, m := range c.items {
		// The MAGNITUDE is tested, then the direction applied. Testing the
		// signed value instead would pass an overpacked bin's negative
		// remainder through the source side's -1 and book a positive
		// arrival where a part left.
		count := int64(c.bin.UOPRemaining) * c.perUnit[m.PartNumber]
		if count <= 0 {
			continue
		}
		txns = append(txns, &cms.Transaction{
			NodeID:           boundary.ID,
			NodeName:         boundary.Name,
			LocationNodeID:   locationID,
			LocationNodeName: locationName,
			Storeroom:        storeroom,
			CatID:            m.PartNumber,
			Delta:            sign * count,
			BinID:            &c.bin.ID,
			BinLabel:         c.bin.Label,
			PayloadCode:      c.bin.PayloadCode,
			SourceType:       sourceType,
			OrderID:          orderID,
			RobotID:          robotID,
		})
	}
	return txns
}

// UncountedLines names the manifest lines a movement could not turn into a
// count, and the payload whose template did not carry them. It is a return
// value, not a log line, because the caller holds the counter and this is a
// loss: the bin crossed a storeroom boundary carrying that part, and nothing
// will book it (PIN: TestBuildMovement_PartNotInTemplateIsReportedNotSwallowed).
// nil means every line that crossed was counted. A drained bin is never
// reported: its counts are zero for a reason the template answered.
type UncountedLines struct {
	PayloadCode string
	CatIDs      []string
}

// postablePerUnit returns how many of each part one unit of a bin's count is,
// keyed by part number, from the payload template: 1 for a template of one line
// (its bin counts pieces), each line's parts_per_cycle for a kit, by
// protocol.ManifestItem's rule. It refuses when a line names no part, so a kit
// cannot double-book under its payload code. nil, nil means no template.
// PIN: TestBuildMovement_OnePartPostsTheBinsCount,
// TestBuildMovement_MultiPartTemplateProducesTwoRowsPerPart,
// TestBuildMovement_UncorrectedLineIsHeldNotPosted.
func postablePerUnit(s Store, payloadCode string) (map[string]int64, error) {
	template, err := templateLines(s, payloadCode)
	if err != nil || template == nil {
		return nil, err
	}
	if unresolved := unresolvedLines(template); len(unresolved) > 0 {
		return nil, fmt.Errorf("payload %s has %d manifest line(s) that name no part (%s): "+
			"a movement of it cannot be posted, because every line on the wire has to carry the "+
			"part number CMS books against. Enter the part on the payloads page",
			payloadCode, len(unresolved), strings.Join(unresolved, ", "))
	}
	// Each line's pieces in one unit of the bin's count, by the count rule
	// (protocol.LinePieces): 1 for a payload of one line, which counts its
	// part's pieces; the line's ratio for a kit, which counts kits.
	lines := domain.ProtocolLines(template)
	perUnit := make(map[string]int64, len(template))
	for i, it := range template {
		perUnit[it.PartNumber] = protocol.LinePieces(lines, i, 1)
	}
	return perUnit, nil
}

// unresolvedLines names the template lines that point at no part. A line names
// a part exactly when it carries a part_id — the foreign key IS the test, which
// is the point of having one instead of a rule about what a string looks like.
func unresolvedLines(items []*payloads.ManifestItem) []string {
	var out []string
	for _, it := range items {
		if it.PartID == 0 {
			out = append(out, it.PartNumber)
		}
	}
	return out
}

// templateLines returns the payload template's manifest lines, or nil when the
// payload has no template. nil and an empty slice are different answers: nil
// means no count can be derived and nothing is emitted, while an empty slice
// means the template exists and lists no parts, so every manifest line is
// reported uncountable. A bin with no payload_code is a bare carrier: no
// template, and no error.
func templateLines(s Store, payloadCode string) ([]*payloads.ManifestItem, error) {
	if payloadCode == "" {
		return nil, nil
	}
	p, err := s.GetPayloadByCode(payloadCode)
	if errors.Is(err, sql.ErrNoRows) {
		// Not found is no reason to fail a movement: Edge can drive a direct
		// load with a code Core has no template for.
		return nil, nil
	}
	if err != nil {
		// Anything else IS worth failing over, and that is the conservative
		// reading: an unreadable template must not silently become a
		// zero-quantity move.
		return nil, fmt.Errorf("get payload by code %q: %w", payloadCode, err)
	}
	items, err := s.ListPayloadManifest(p.ID)
	if err != nil {
		return nil, err
	}
	if items == nil {
		// A template with no lines still EXISTS, and the caller has to be able
		// to tell that from "no template". A nil slice from the store would
		// collapse the two.
		items = []*payloads.ManifestItem{}
	}
	return items, nil
}
